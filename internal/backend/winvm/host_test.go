package winvm

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
)

// newHostFixture is a pool with one local VM "a" and one remote host "pc".
func newHostFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	api := newFakeDocker()
	ex := &fakeExec{}
	p, err := newPool(Config{
		Instance: "main", HostID: "h1", StateDir: filepath.Join(dir, "state"), Slice: "runner-warden-main.slice",
		SSHReadyTimeout: 50 * time.Millisecond, StopSSHTimeout: 20 * time.Millisecond, SSHPoll: time.Millisecond,
		HostProbe: 50 * time.Millisecond,
		Windows: config.Windows{
			Enabled: true, MaxConcurrent: 1, Image: "dockurr/windows", SSHUser: "runner",
			SSHKeyFile: filepath.Join(dir, "key"), RunnerDir: `C:\actions-runner`, WorkDir: `C:\rw`,
			RunnerVersion: "2.999.0", IdleTTL: config.Duration(time.Minute),
			VMs: []config.WindowsVM{{
				Name: "a", Targets: []string{"*"}, Mem: 8 << 30, CPUs: 4, Version: "11", DiskSize: "96G", SSHPort: 2222,
				StorageDir: filepath.Join(dir, "vm", "a", "storage"), OEMDir: filepath.Join(dir, "vm", "a", "oem"),
			}},
			Hosts: []config.WindowsHost{{Name: "pc", Address: "pc.tail", SSHUser: "kyle", Targets: []string{"*"}}},
		},
	}, api, func(config.WindowsVM) (Exec, error) { return ex, nil })
	if err != nil {
		t.Fatal(err)
	}
	p.setupKeys["pc"] = hostSetupKey() // set up already; autosetup_test covers a new host
	return &fixture{t: t, pool: p, api: api, ex: ex, dir: dir}
}

func TestHostMembers(t *testing.T) {
	f := newHostFixture(t)
	v := f.pool.vms["pc"]
	if !v.IsRemote() || sshAddr(v) != "pc.tail:22" || sshUser(f.pool.cfg.Windows, v) != "kyle" {
		t.Fatalf("%+v", v)
	}
	if f.pool.MemFor("pc") != 0 || !f.pool.IsRemote("pc") || f.pool.IsRemote("a") {
		t.Fatal("remote host must hold no memory here")
	}
	if c := f.pool.Caps(); c.MaxConcurrent != 2 {
		t.Fatalf("one licence plus one host: %+v", c)
	}
}

func TestPickUsesHostOnlyWhenUp(t *testing.T) {
	f := newHostFixture(t)
	tgt := core.Target{Owner: "o"}
	if vm, ok := f.pool.Pick(tgt); !ok || vm != "a" {
		t.Fatalf("down host: boot the VM, got %q %v", vm, ok)
	}
	if vm, ok := f.pool.Pick(tgt); ok {
		t.Fatalf("a down host is never booted, got %q", vm)
	}
	f.setUp("pc", time.Now())
	if vm, ok := f.pool.Pick(tgt); !ok || vm != "pc" {
		t.Fatalf("up host takes the job, got %q %v", vm, ok)
	}
	// The host uses no licence: with "a" released, it can still boot.
	f.pool.Release("a")
	if vm, ok := f.pool.Pick(tgt); !ok || vm != "a" {
		t.Fatalf("licence counted the host: %q %v", vm, ok)
	}
}

func TestProbeMarksHostUpAndDown(t *testing.T) {
	f := newHostFixture(t)
	ctx := context.Background()
	f.ex.handler = func(string, string) (string, string, int, error) { return "", "", -1, errors.New("no route") }
	if err := f.pool.EnsureUp(ctx, "pc"); !errors.Is(err, ErrHostDown) || f.pool.Up("pc") {
		t.Fatalf("unreachable: %v up=%v", err, f.pool.Up("pc"))
	}
	f.ex.handler = nil
	f.pool.StopIdle(ctx, time.Now().Add(time.Hour))
	if !f.pool.Up("pc") || !f.pool.HostsUp()["pc"] {
		t.Fatal("StopIdle should re-probe a down host")
	}
	if len(f.api.created)+len(f.api.started)+len(f.api.stopped) != 0 {
		t.Fatal("a host has no container to touch")
	}
	// An idle reachable host is never stopped.
	if stopped := f.pool.StopIdle(ctx, time.Now().Add(time.Hour)); len(stopped) != 0 || !f.pool.Up("pc") {
		t.Fatalf("stopped %v", stopped)
	}
}

func TestStartOnHostUsesS4UAndGuestStats(t *testing.T) {
	f := newHostFixture(t)
	ctx := context.Background()
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "state=$state") {
			return "state=Running procs=2 log=10 diag=5 cpu=321 mem=4096", "", 0, nil
		}
		return defaultGuest(s)
	}
	h, err := f.pool.Start(ctx, spec("rw-h1-pc", "pc"))
	if err != nil {
		t.Fatal(err)
	}
	js, ok := f.ex.find("Register-ScheduledTask")
	if !ok || !strings.Contains(js.script, "S4U") {
		t.Fatal("host jobs default to an S4U task")
	}
	u, err := f.pool.Stats(ctx, h)
	if err != nil || !u.Alive || u.CPUSeconds != 321 || u.MemCurrent != 4096 || u.LogBytes != 15 {
		t.Fatalf("%+v %v", u, err)
	}
	if len(f.api.created) != 0 {
		t.Fatal("started a container for a host")
	}
}

func TestProvisionRefusesHost(t *testing.T) {
	f := newHostFixture(t)
	if err := f.pool.Provision(context.Background(), "pc", ""); !errors.Is(err, ErrRemote) {
		t.Fatal(err)
	}
	if !strings.Contains(HostScript("ssh-ed25519 AAAA k"), "administrators_authorized_keys") {
		t.Fatal("host script must trust the key")
	}
}

func TestPickNamed(t *testing.T) {
	f := newHostFixture(t)
	tgt := core.Target{Owner: "o"}
	if _, ok := f.pool.PickNamed("pc", tgt); ok {
		t.Fatal("a down host is never picked")
	}
	if _, _, remote, idle := f.pool.PeekNamed("pc"); !remote || idle {
		t.Fatal("down host: remote, not idle")
	}
	f.setUp("pc", time.Now())
	if vm, ok := f.pool.PickNamed("pc", tgt); !ok || vm != "pc" {
		t.Fatalf("%q %v", vm, ok)
	}
	if _, ok := f.pool.PickNamed("pc", tgt); ok {
		t.Fatal("claimed host picked twice")
	}
	if _, ok := f.pool.PickNamed("nope", tgt); ok {
		t.Fatal("unknown vm")
	}
	if mem, up, _, idle := f.pool.PeekNamed("a"); up || !idle || mem == 0 {
		t.Fatal("stopped local vm can boot")
	}
}

func TestEnsurePackages(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.Packages = []config.WindowsPackage{{ID: "Microsoft.VisualStudio.2022.BuildTools", Override: "--quiet --add Microsoft.VisualStudio.Workload.VCTools"}}
	f.setUp("pc", time.Now())
	if got := f.pool.PackagesPending(); len(got) != 1 || got[0] != "pc" || !f.pool.NeedsPackages("pc") {
		t.Fatalf("pending %v", got)
	}
	fail := true
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "Invoke-Winget @('list'") {
			if fail {
				return "failed Microsoft.VisualStudio.2022.BuildTools -1\n", "", 0, nil
			}
			return "installed Microsoft.VisualStudio.2022.BuildTools\n", "", 0, nil
		}
		return defaultGuest(s)
	}
	now := time.Now()
	f.pool.now = func() time.Time { return now }
	if _, err := f.pool.EnsurePackages(context.Background(), "pc"); err == nil || !f.pool.NeedsPackages("pc") {
		t.Fatal("a failed install is reported and retried")
	}
	if r := f.pool.Repairs(); len(r) != 1 || r[0].State != core.RepairFailed || r[0].Step != core.StepPackages || r[0].Error == "" {
		t.Fatalf("the failure is shown in status: %+v", r)
	}
	fail = false
	if got, err := f.pool.EnsurePackages(context.Background(), "pc"); got != nil || err != nil || len(f.pool.PackagesPending()) != 0 {
		t.Fatal("a failed install waits for its backoff")
	}
	now = now.Add(2 * time.Minute)
	got, err := f.pool.EnsurePackages(context.Background(), "pc")
	if err != nil || len(got) != 1 || f.pool.NeedsPackages("pc") || len(f.pool.PackagesPending()) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	js, _ := f.ex.find("Invoke-Winget @('list'")
	if !strings.Contains(js.script, `DesktopAppInstaller_*__8wekyb3d8bbwe\winget.exe`) {
		t.Fatal("winget must run from its install dir, not the Store alias")
	}
	if !strings.Contains(js.script, "ov = '--quiet --add Microsoft.VisualStudio.Workload.VCTools'") {
		t.Fatal("override not passed")
	}
	if got, err := f.pool.EnsurePackages(context.Background(), "pc"); err != nil || got != nil {
		t.Fatal("ensured packages are not re-run")
	}
	if r := f.pool.Repairs(); r[0].State != core.RepairOK {
		t.Fatalf("%+v", r)
	}
	// An idle member is checked again later: a package whose check path
	// went missing is reinstalled.
	now = now.Add(packagesVerifyEvery)
	if got := f.pool.PackagesPending(); len(got) != 1 || got[0] != "pc" {
		t.Fatalf("due its periodic check: %v", got)
	}
	n := len(f.ex.calls)
	if _, err := f.pool.EnsurePackages(context.Background(), "pc"); err != nil || len(f.ex.calls) == n {
		t.Fatalf("the check ran: %v", err)
	}
	// A job that finds no rustup makes the set due again at once.
	f.pool.recheckPackages("pc")
	if got := f.pool.PackagesPending(); len(got) != 1 {
		t.Fatalf("recheck: %v", got)
	}
}

func TestHostRunsSeveralJobs(t *testing.T) {
	f := newHostFixture(t)
	f.pool.vms["pc"] = func() config.WindowsVM { v := f.pool.vms["pc"]; v.Slots = 2; return v }()
	f.setUp("pc", time.Now())
	tgt := core.Target{Owner: "o"}
	ctx := context.Background()
	for i, name := range []string{"rw-h1-pc", "rw-h1-pc2"} {
		vm, ok := f.pool.PickNamed("pc", tgt)
		if !ok {
			t.Fatalf("slot %d not free", i+1)
		}
		s := spec(name, vm)
		if _, err := f.pool.Start(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := f.pool.PickNamed("pc", tgt); ok {
		t.Fatal("both slots are taken")
	}
	starts := 0
	for _, c := range f.ex.calls {
		if strings.Contains(c.script, "Register-ScheduledTask") {
			starts++
			if strings.Contains(c.script, "Get-ScheduledTask -TaskName 'rw-*'") {
				t.Fatal("a shared host must not sweep the other job")
			}
			if starts == 2 && !strings.Contains(c.script, `C:\actions-runner-s2`) {
				t.Fatal("second job gets its own runner install")
			}
		}
	}
	if starts != 2 {
		t.Fatalf("starts %d", starts)
	}
	if err := f.pool.Cleanup(ctx, "rw-h1-pc"); err != nil {
		t.Fatal(err)
	}
	if js, _ := f.ex.find("Unregister-ScheduledTask -TaskName $tn"); strings.Contains(js.script, "$env:TEMP") {
		t.Fatal("never wipe the user's TEMP on a host")
	}
	if _, ok := f.pool.PickNamed("pc", tgt); !ok {
		t.Fatal("a freed slot takes the next job")
	}
}

func TestKeptWorkFolderIsPerSlot(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.KeepWork = true
	v := f.pool.vms["pc"]
	v.Slots = 2
	f.pool.vms["pc"] = v

	// Two runners about to start on a two-job host: a kept folder each.
	one, two := f.pool.WorkFolder("pc", "rw-h1-1"), f.pool.WorkFolder("pc", "rw-h1-2")
	if one != `C:\rw\_work` || two != `C:\rw\_work-s2` {
		t.Fatalf("kept work folders: %s, %s", one, two)
	}
	if again := f.pool.WorkFolder("pc", "rw-h1-1"); again != one {
		t.Fatalf("asking twice moved the runner: %s then %s", one, again)
	}
	// No slot left: the per-job folder, never a shared kept one.
	if got := f.pool.WorkFolder("pc", "rw-h1-3"); got != `C:\rw\rw-h1-3\_work` {
		t.Fatalf("work folder with every slot held: %s", got)
	}
	// A runner that never starts gives its slot back.
	if err := f.pool.Cleanup(context.Background(), "rw-h1-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.pool.WorkFolder("pc", "rw-h1-4"); got != one {
		t.Fatalf("freed slot's folder was not reused: %s", got)
	}
	// So does one whose hold ran out.
	f.pool.now = func() time.Time { return time.Now().Add(2 * heldSlotTTL) }
	if got := f.pool.WorkFolder("pc", "rw-h1-5"); got != one {
		t.Fatalf("expired hold still kept its slot: %s", got)
	}
}

func TestKeepWorkOffChangesNothing(t *testing.T) {
	f := newHostFixture(t)
	if got := f.pool.WorkFolder("a", "rw-h1-1"); got != `C:\rw\rw-h1-1\_work` {
		t.Fatalf("work folder with keep_work off: %s", got)
	}
	if len(f.pool.held) != 0 {
		t.Fatal("a slot was held with keep_work off")
	}
}

func TestStartUsesTheHeldSlotsKeptFolder(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.KeepWork = true
	v := f.pool.vms["pc"]
	v.Slots = 2
	f.pool.vms["pc"] = v
	ctx := context.Background()

	// The second runner to ask starts first: each still gets its own slot.
	first, second := f.pool.WorkFolder("pc", "rw-h1-1"), f.pool.WorkFolder("pc", "rw-h1-2")
	if _, err := f.pool.Start(ctx, spec("rw-h1-2", "pc")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Start(ctx, spec("rw-h1-1", "pc")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"rw-h1-1": first, "rw-h1-2": second} {
		if got := f.pool.WorkFolder("pc", name); got != want {
			t.Fatalf("%s runs in %s, its JIT config says %s", name, got, want)
		}
	}
	if len(f.pool.held) != 0 {
		t.Fatal("a started runner still holds a promise")
	}
	// Cleanup takes the job dir and leaves the kept folder for the next job.
	if err := f.pool.Cleanup(ctx, "rw-h1-2"); err != nil {
		t.Fatal(err)
	}
	if got := f.pool.WorkFolder("pc", "rw-h1-3"); got != second {
		t.Fatalf("the next job in the slot got %s, not the kept %s", got, second)
	}
}

func TestDirectPackagesScriptAndKey(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	p := config.WindowsPackage{ID: "rustup", URL: "https://example.test/rustup-init.exe", SHA256: sha, Args: "-y", Check: `%USERPROFILE%\.cargo\bin\rustup.exe`}
	s := packagesScript([]config.WindowsPackage{p})
	for _, want := range []string{"url = 'https://example.test/rustup-init.exe'", "sha = '" + sha + "'", "check = '%USERPROFILE%\\.cargo\\bin\\rustup.exe'", "if ($p.url) { Install-Direct $p; continue }", "Get-FileHash", "$f = Join-Path $d $name"} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	// rustup-init.exe decides from its own file name whether it is the
	// installer; saved under any other name it exits 1 as an unknown proxy.
	if strings.Contains(s, `("rw-pkg-" + $p.id + $ext)`) {
		t.Error("the installer must keep the file name from its url")
	}
	q := p
	q.SHA256 = strings.Repeat("cd", 32)
	if packagesKey([]config.WindowsPackage{p}) == packagesKey([]config.WindowsPackage{q}) {
		t.Fatal("a new digest must re-check the members")
	}
}

func TestHostCPULimitReachesTheJob(t *testing.T) {
	f := newHostFixture(t)
	f.setUp("pc", time.Now())
	v := f.pool.vms["pc"]
	v.CPUs = 6
	f.pool.vms["pc"] = v
	started := map[string]bool{}
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		for vm, cpus := range map[string]int{"pc": 6, "a": 0} {
			j := f.pool.paths("rw-h1-" + vm)
			if strings.Contains(s, cpuLimitSnippet(j.Cmd(), cpus)) {
				started[vm] = true
			}
		}
		return "rw-ready", "", 0, nil
	}
	if _, err := f.pool.Start(context.Background(), spec("rw-h1-pc", "pc")); err != nil {
		t.Fatal(err)
	}
	if !started["pc"] {
		t.Fatal("the host's jobs start without its cpu limit")
	}
	// A VM's cpus size its container; its jobs may use all of them.
	f.setUp("a", time.Now())
	if _, err := f.pool.Start(context.Background(), spec("rw-h1-a", "a")); err != nil {
		t.Fatal(err)
	}
	if !started["a"] {
		t.Fatal("a VM's jobs are limited inside the VM")
	}
}

// Jobs that can overlap never share a CARGO_HOME, and a restarted daemon still
// removes the one a job had. A lone job keeps the user's.
func TestOverlappingJobsGetTheirOwnCargoHome(t *testing.T) {
	ctx := context.Background()
	f := newHostFixture(t)
	f.setUp("pc", time.Now())
	started := func(name string) string {
		t.Helper()
		if _, err := f.pool.Start(ctx, spec(name, "pc")); err != nil {
			t.Fatal(err)
		}
		return startJobScript(f.pool.paths(name), f.pool.taskLogon(f.pool.vms["pc"]), true, 0)
	}
	const env = `set "CARGO_HOME=`
	if s := started("rw-h1-0"); strings.Contains(s, env) {
		t.Fatal("a lone job lost the user's cargo home")
	}
	if err := f.pool.Cleanup(ctx, "rw-h1-0"); err != nil {
		t.Fatal(err)
	}

	v := f.pool.vms["pc"]
	v.Slots = 2
	f.pool.vms["pc"] = v
	homes := map[string]bool{}
	for _, name := range []string{"rw-h1-1", "rw-h1-2"} {
		if s := started(name); !strings.Contains(s, env+f.pool.paths(name).CargoHome()+`"`) || f.ex.count(s) != 1 {
			t.Fatalf("%s started without its own cargo home", name)
		}
		homes[f.pool.paths(name).CargoHome()] = true
	}
	if len(homes) != 2 {
		t.Fatalf("two running jobs share a cargo home: %v", homes)
	}
	recs, err := f.pool.loadState("pc")
	if err != nil || len(recs) != 2 || !recs[0].OwnCargo || !recs[1].OwnCargo {
		t.Fatalf("saved runners %+v, %v", recs, err)
	}
}
