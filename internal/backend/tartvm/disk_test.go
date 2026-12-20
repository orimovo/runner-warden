package tartvm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

const gb = int64(1) << 30

// diskMac answers the disk scripts; free space is in KiB.
type diskMac struct {
	fakeMac
	guestKB, hostKB int64
	tools           string // scanToolsScript output
	dirs            string // reconcile output
	tart            string // tart list output
	caches          string // guestCacheScript output
	removed         []string
}

func (f *diskMac) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	switch {
	case cmd == "/bin/sh -s" && strings.Contains(stdin, "TART_HOME"):
		f.calls = append(f.calls, call{cmd, stdin})
		return fmt.Sprintf("%d %d\n", 500*gb/1024, f.hostKB), "", 0, nil
	case strings.HasSuffix(cmd, " list --format json"):
		f.calls = append(f.calls, call{cmd, stdin})
		return f.tart, "", 0, nil
	case strings.Contains(stdin, "df -k /System/Volumes/Data |"):
		f.calls = append(f.calls, call{cmd, stdin})
		return fmt.Sprintf("%d %d\n", 100*gb/1024, f.guestKB), "", 0, nil
	case strings.Contains(stdin, "printf 'tool"):
		f.calls = append(f.calls, call{cmd, stdin})
		return f.tools, "", 0, nil
	case strings.Contains(stdin, "printf 'cache"):
		f.calls = append(f.calls, call{cmd, stdin})
		return f.caches, "", 0, nil
	case strings.Contains(stdin, "printf 'dir"):
		f.calls = append(f.calls, call{cmd, stdin})
		return f.dirs, "", 0, nil
	case strings.Contains(stdin, `rm -rf "$T/`):
		f.calls = append(f.calls, call{cmd, stdin})
		var out strings.Builder
		for _, l := range strings.Split(stdin, "\n") {
			if _, rest, ok := strings.Cut(l, `echo "gone `); ok {
				n := strings.TrimSuffix(rest, `"`)
				f.removed = append(f.removed, n)
				out.WriteString("gone " + n + "\n")
			}
		}
		return out.String(), "", 0, nil
	}
	return f.fakeMac.Command(ctx, cmd, stdin)
}

func newDiskHost(t *testing.T, f *diskMac, now time.Time, p DiskPolicy) *Host {
	t.Helper()
	h := newTestHost(t, &f.fakeMac, now)
	h.cfg.Cmd = f
	h.cfg.Disk = p
	return h
}

func toolLine(name string, gib int64, born, used time.Time) string {
	return fmt.Sprintf("tool\t%s\t%d\t%d\t%d\n", name, gib*gb/1024, born.Unix(), used.Unix())
}

// Three 4 GiB Flutter SDKs against a 10 GiB budget and an 8 GiB target: the
// coldest one that is not pinned goes after the job, and only it.
func TestCleanupTrimsColdestUnpinnedTool(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	day := 24 * time.Hour
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tools: toolLine("flutter/3.24.0-stable", 4, now.Add(-90*day), now.Add(-time.Hour)) +
			toolLine("flutter/custom-3.47.6", 4, now.Add(-200*day), time.Unix(0, 0)) +
			toolLine("flutter/3.19.6-stable", 4, now.Add(-120*day), now.Add(-30*day)) +
			toolLine("node/20.11.0", 0, now.Add(-10*day), time.Unix(0, 0)) +
			"garbage line\n",
		tart: `[{"Source":"local","Name":"runner-xcode","Size":60,"Running":true,"State":"running"},
			{"Source":"local","Name":"runner-base","Size":7.5,"Running":false,"State":"stopped"},
			{"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-sequoia-xcode:latest","Size":40,"Running":false,"State":"stopped"}]`}
	h := newDiskHost(t, f, now, DiskPolicy{ToolCacheMax: 10 * gb, ToolCacheTarget: 8 * gb, Pinned: []string{"flutter/custom-*"},
		MinGuestFree: 10 * gb, MinHostFree: 20 * gb})
	ctx := context.Background()
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU"}); err != nil {
		t.Fatal(err)
	}
	f.removed = nil
	if err := h.Cleanup(ctx, runner); err != nil {
		t.Fatal(err)
	}
	if len(f.removed) != 1 || f.removed[0] != "flutter/3.19.6-stable" {
		t.Fatalf("removed %v, want the coldest unpinned SDK", f.removed)
	}
	d := h.Disk()
	if d.ToolCache != 8*gb || len(d.Tools) != 3 || d.Tools[0].Name != "flutter/3.24.0-stable" || len(d.Evicted) != 1 {
		t.Fatalf("%+v", d)
	}
	for _, tv := range d.Tools {
		if tv.Pinned != (tv.Name == "flutter/custom-3.47.6") {
			t.Errorf("%s pinned=%v", tv.Name, tv.Pinned)
		}
	}
	if d.GuestFree != 50*gb || d.HostFree != 100*gb || d.Paused != "" || !h.Accepting() {
		t.Fatalf("free space: %+v", d)
	}
	if len(d.Unused) != 2 || d.Unused[0].Source != "OCI" || d.Unused[1].Name != "runner-base" || d.Unused[1].Bytes != 7_500_000_000 {
		t.Fatalf("unused VMs: %+v", d.Unused)
	}
	for _, c := range f.calls {
		if strings.Contains(c.cmd, "tart delete") || strings.Contains(c.stdin, "tart delete") {
			t.Fatal("VMs must never be deleted")
		}
	}
}

func TestNoTrimWhileUnderBudgetOrWhileAJobRuns(t *testing.T) {
	ts := []core.ToolVersion{{Name: "a/1", Bytes: 4 * gb}, {Name: "b/1", Bytes: 4 * gb}}
	p := DiskPolicy{ToolCacheMax: 10 * gb, ToolCacheTarget: 6 * gb}
	if v := pickEvictions(ts, 8*gb, p, false); v != nil {
		t.Fatalf("under budget: %v", v)
	}
	if v := pickEvictions(ts, 8*gb, p, true); len(v) != 1 || v[0].Name != "b/1" {
		t.Fatalf("low disk trims to target: %v", v)
	}
	if v := pickEvictions(ts, 20*gb, DiskPolicy{}, true); v != nil {
		t.Fatalf("no budget keeps every tool: %v", v)
	}
	if v := pickEvictions([]core.ToolVersion{{Name: `x/$(rm -rf ~)`, Bytes: 20 * gb}}, 20*gb, p, false); v != nil {
		t.Fatalf("unsafe name evicted: %v", v)
	}

	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tools: toolLine("a/1", 20, now, now)}
	h := newDiskHost(t, f, now, DiskPolicy{ToolCacheMax: 10 * gb, ToolCacheTarget: 8 * gb})
	ctx := context.Background()
	_ = h.Probe(ctx)
	f.removed = nil
	_ = h.Adopt(ctx, core.Handle{RunnerName: runner})
	h.checked = time.Time{}
	h.periodic(ctx)
	if len(f.removed) != 0 {
		t.Fatal("trimmed while a runner was active")
	}
	// A cleanup of a runner this host never ran must not trim either.
	if err := h.Cleanup(ctx, "rw-ci-h1-0000ffff"); err != nil || len(f.removed) != 0 {
		t.Fatalf("%v %v", err, f.removed)
	}
}

// Low guest disk at start: idle cleanup runs, and if space is still short the
// host pauses, names the guest disk, and resumes once space is back.
func TestStartPausesOnLowDiskAndResumes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 3 * gb / 1024, hostKB: 100 * gb / 1024}
	h := newDiskHost(t, f, now, DiskPolicy{MinGuestFree: 10 * gb, MinHostFree: 20 * gb})
	ctx := context.Background()
	_ = h.Probe(ctx)
	if h.Accepting() || !strings.Contains(h.Disk().Paused, "guest disk vm1") {
		t.Fatalf("probe must pause a full guest: %+v", h.Disk())
	}
	_, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU"})
	if err == nil || !strings.Contains(err.Error(), "guest disk") || strings.Contains(err.Error(), "tart disk") {
		t.Fatalf("start: %v", err)
	}
	var pruned bool
	for _, c := range f.calls {
		pruned = pruned || (strings.Contains(c.stdin, "DerivedData") && strings.Contains(c.stdin, fmt.Sprint(forcePruneKB)))
		if strings.Contains(c.stdin, "launchctl bootstrap") {
			t.Fatal("a paused host started a runner")
		}
	}
	if !pruned {
		t.Fatal("low disk must clear the guest's caches first")
	}
	f.guestKB, f.hostKB = 50*gb/1024, 5*gb/1024
	_ = h.Probe(ctx)
	if d := h.Disk(); d.Paused == "" || strings.Contains(d.Paused, "guest") || !strings.Contains(d.Paused, "tart disk") {
		t.Fatalf("host disk must be named on its own: %q", d.Paused)
	}
	f.hostKB = 100 * gb / 1024
	_ = h.Probe(ctx)
	if !h.Accepting() {
		t.Fatalf("still paused: %q", h.Disk().Paused)
	}
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU"}); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileRemovesOnlyAbandonedDirs(t *testing.T) {
	active := map[string]bool{"rw-ci-h1-00000001": true}
	out := strings.Join([]string{
		"dir\trw-ci-h1-00000001\t9999\t0", // active here
		"dir\trw-ci-h1-00000002\t9999\t1", // launchd job or process running
		"dir\trw-ci-h1-00000003\t60\t0",   // inside the grace period
		"dir\trw-ci-h1-00000004\t9999\t0", // abandoned
		"dir\tother-name\t9999\t0",        // not ours
	}, "\n")
	h := New(Config{Prefix: "rw-ci", HostID: "h1"})
	got := abandoned(out, 10*time.Minute, h.valid, func(n string) bool { return active[n] })
	if len(got) != 1 || got[0] != "rw-ci-h1-00000004" {
		t.Fatalf("%v", got)
	}

	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024, dirs: out}
	hh := newDiskHost(t, f, now, DiskPolicy{})
	_ = hh.Adopt(context.Background(), core.Handle{RunnerName: "rw-ci-h1-00000001"})
	_ = hh.Probe(context.Background())
	var rm int
	for _, c := range f.calls {
		if strings.Contains(c.stdin, "rm -rf \"$D\"") {
			rm++
			if !strings.Contains(c.stdin, "rw-ci-h1-00000004") {
				t.Fatalf("removed the wrong dir: %s", c.stdin)
			}
		}
	}
	if rm != 1 || hh.Disk().Abandoned != 1 {
		t.Fatalf("rm=%d %+v", rm, hh.Disk())
	}
}

// markUsed runs for real under sh, with ps faked: every tool version a
// process runs from gets a use recorded outside the cache.
func TestMarkUsedRecordsToolsFromProcesses(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	tools := filepath.Join(home, "rw/main/_tool")
	for _, d := range []string{"flutter/3.24.0-stable/bin", "node/20.11.0/arm64/bin", "java/17/arm64"} {
		if err := os.MkdirAll(filepath.Join(tools, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	ps := "#!/bin/sh\necho '" + tools + "/flutter/3.24.0-stable/bin/cache/dart-sdk/bin/dart --packages=x'\n" +
		"echo 'env PATH=" + tools + "/node/20.11.0/arm64/bin:/usr/bin node x.js'\n" +
		"echo '/usr/bin/true " + tools + "/gone/1/x'\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(ps), 0o700); err != nil { //nolint:gosec // the fake ps must be executable
		t.Fatal(err)
	}
	h := New(Config{Instance: "main"})
	cmd := exec.Command("/bin/sh", "-c", "set -u\n"+h.markUsed("ps -A -o command="))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	used := filepath.Join(home, "rw/main/tool-used")
	for _, want := range []string{"flutter/3.24.0-stable", "node/20.11.0"} {
		if _, err := os.Stat(filepath.Join(used, want)); err != nil {
			t.Errorf("%s not marked: %v", want, err)
		}
	}
	for _, not := range []string{"java/17", "gone/1"} {
		if _, err := os.Stat(filepath.Join(used, not)); err == nil {
			t.Errorf("%s marked", not)
		}
	}
	if _, err := os.Stat(filepath.Join(tools, "flutter/3.24.0-stable/.rw-last-used")); err == nil {
		t.Error("nothing may be written inside an SDK")
	}
}

func TestPinnedPatterns(t *testing.T) {
	for _, c := range []struct {
		name string
		pins []string
		want bool
	}{
		{"flutter/custom-3.47.6", []string{"flutter/custom-*"}, true},
		{"flutter/3.24.0-stable", []string{"flutter/custom-*"}, false},
		{"flutter/3.24.0-stable", []string{"flutter"}, true},
		{"node/20.11.0", []string{"flutter"}, false},
	} {
		if got := pinned(c.name, c.pins); got != c.want {
			t.Errorf("%s %v: %v", c.name, c.pins, got)
		}
	}
}

func TestCleanupNowDryRunThenForReal(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tools: toolLine("flutter/a", 4, now, now) + toolLine("flutter/b", 4, now.Add(-time.Hour), now.Add(-time.Hour)) +
			toolLine("flutter/c", 4, now.Add(-2*time.Hour), now.Add(-2*time.Hour)),
		dirs: "dir\trw-ci-h1-00000004\t9999\t0\n"}
	h := newDiskHost(t, f, now, DiskPolicy{ToolCacheMax: 20 * gb, ToolCacheTarget: 8 * gb})
	ctx := context.Background()
	if r := h.CleanupNow(ctx, false, 0); r.Error != "host is unreachable" {
		t.Fatalf("%+v", r)
	}
	_ = h.Probe(ctx)
	f.calls, f.removed = nil, nil
	r := h.CleanupNow(ctx, true, 0)
	if r.Error != "" || len(r.Tools) != 1 || r.Tools[0].Name != "flutter/c" || len(r.Abandoned) != 1 || r.Before.GuestFree != 50*gb {
		t.Fatalf("dry run: %+v", r)
	}
	for _, c := range f.calls {
		if strings.Contains(c.stdin, "rm -rf") {
			t.Fatalf("dry run changed something: %s", c.stdin)
		}
	}
	// Under the 20 GiB budget, but on request the cache still goes to its target.
	r = h.CleanupNow(ctx, false, 0)
	if r.Error != "" || !r.CachesCleared || len(f.removed) != 1 || f.removed[0] != "flutter/c" || r.After.ToolCache != 8*gb || len(r.Abandoned) != 1 {
		t.Fatalf("cleanup: %+v removed=%v", r, f.removed)
	}
	_ = h.Adopt(ctx, core.Handle{RunnerName: runner})
	if r := h.CleanupNow(ctx, false, 0); !strings.Contains(r.Error, "a job is running") {
		t.Fatalf("must not clean under a running job: %+v", r)
	}
}

// A repo's keep_tools land in the guest (for real, under sh) and pin the
// matching versions until the repo has had no job here for pinLapse.
func TestRepoPins(t *testing.T) {
	home := t.TempDir()
	h := New(Config{Instance: "main"})
	run := func(script string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", "set -u\n"+script)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	file := filepath.Join(home, "rw/main/tool-pins/acme__app")
	run(h.pinScript(&core.ToolPins{Repo: "acme/app", Patterns: []string{"flutter/isolink-*", "bad;rm", "cocoapods"}}))
	b, err := os.ReadFile(file) //nolint:gosec // a path under the test's temp dir
	if err != nil || string(b) != "flutter/isolink-*\ncocoapods\n" {
		t.Fatalf("%q %v", b, err)
	}
	if h.pinScript(nil) != "" || h.pinScript(&core.ToolPins{Repo: "../x"}) != "" {
		t.Fatal("unknown pins or an unsafe repo must leave the guest alone")
	}
	run(h.pinScript(&core.ToolPins{Repo: "acme/app"})) // keep_tools removed
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("a repo that pins nothing must drop its pins")
	}

	now := time.Unix(1_800_000_000, 0)
	out := toolLine("flutter/isolink-3.47.6", 4, now.Add(-400*24*time.Hour), time.Unix(0, 0)) +
		toolLine("flutter/stable-3.24.0-arm64", 4, now, now) +
		toolLine("cocoapods/1.15.0", 1, now, now) +
		"pin\tacme__app\t3600\tflutter/isolink-*\n" +
		fmt.Sprintf("pin\told__repo\t%d\tcocoapods\n", int64(31*24*3600))
	ts := parseTools(out, nil, parsePins(out))
	for _, tv := range ts {
		want := tv.Name == "flutter/isolink-3.47.6"
		if tv.Pinned != want || (want && tv.PinnedBy != "acme/app") {
			t.Errorf("%+v", tv)
		}
	}
	if v := pickEvictions(ts, 9*gb, DiskPolicy{ToolCacheMax: 8 * gb, ToolCacheTarget: 4 * gb}, false); len(v) != 2 || slices.ContainsFunc(v, func(t core.ToolVersion) bool { return t.Pinned }) {
		t.Fatalf("evicted %v", v)
	}
}

func TestStartRecordsRepoPins(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024}
	h := newDiskHost(t, f, now, DiskPolicy{})
	ctx := context.Background()
	_ = h.Probe(ctx)
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU", KeepTools: &core.ToolPins{Repo: "acme/app", Patterns: []string{"flutter/isolink-*"}}}); err != nil {
		t.Fatal(err)
	}
	last := f.calls[len(f.calls)-1].stdin
	if !strings.Contains(last, `cat > "$P/acme__app" <<'PINS'`+"\nflutter/isolink-*\nPINS\n") {
		t.Fatalf("start script lacks the pins:\n%s", last)
	}
}

// tart lists a pulled image by tag and by digest; it is one image. VMs of
// other hosts on the same Mac are in use, running or not.
func TestUnusedVMsCountsEachImageOnce(t *testing.T) {
	out := `[
	 {"Source":"local","Name":"runner-xcode","Size":60,"Running":true,"State":"running"},
	 {"Source":"local","Name":"runner-kscript","Size":40,"Running":false,"State":"stopped"},
	 {"Source":"local","Name":"runner-base","Size":36,"Running":false,"State":"stopped"},
	 {"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-xcode:latest","Size":83,"Running":false,"State":"stopped"},
	 {"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-xcode@sha256:f831","Size":83,"Running":false,"State":"stopped"},
	 {"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-base@sha256:4aaa","Size":32,"Running":false,"State":"stopped"},
	 {"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-base:old","Size":30,"Running":false,"State":"stopped"}]`
	vs, err := unusedVMs(out, []string{"runner-xcode", "runner-kscript"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, v := range vs {
		names = append(names, v.Name)
	}
	want := []string{"ghcr.io/cirruslabs/macos-tahoe-xcode:latest", "runner-base", "ghcr.io/cirruslabs/macos-tahoe-base@sha256:4aaa", "ghcr.io/cirruslabs/macos-tahoe-base:old"}
	if !slices.Equal(names, want) {
		t.Fatalf("%v", names)
	}
}
