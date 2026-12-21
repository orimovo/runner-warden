package winvm

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestWindowsStartJobCPULimit runs the real start script with a stand-in
// runner that reports the CPUs a process of the job gets.
func TestWindowsStartJobCPULimit(t *testing.T) {
	if os.Getenv("RW_WINDOWS_TESTS") == "" {
		t.Skip("set RW_WINDOWS_TESTS=1: registers scheduled tasks on this machine")
	}
	n := runtime.NumCPU()
	if n < 2 || n > 62 {
		t.Skipf("needs 2-62 CPUs, have %d", n)
	}
	all := uint64(1)<<n - 1
	last := uint64(1) << (n - 1)
	for name, tc := range map[string]struct {
		cpus  int
		mask  uint64
		cargo string
	}{
		"no limit":          {0, all, ""},
		"last cpu only":     {1, last, "1"},
		"more than it has":  {n + 1, all, ""},
		"all but the first": {n - 1, all &^ 1, strconv.Itoa(n - 1)},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			// A space in the path: the command line must keep its quoting.
			j := jobPaths{Runner: "my-ci-cpu-" + strconv.Itoa(tc.cpus), RunnerDir: filepath.Join(root, "actions runner"), WorkRoot: filepath.Join(root, "work root")}
			out := filepath.Join(root, "report.json")
			probe := `@{Mask=[string][uint64](Get-Process -Id $PID).ProcessorAffinity.ToInt64(); Cargo=[string]$env:CARGO_BUILD_JOBS; Nextest=[string]$env:NEXTEST_TEST_THREADS; Cfg=$env:ACTIONS_RUNNER_INPUT_JITCONFIG} | ConvertTo-Json | Set-Content -Encoding ascii ` + psq(out+".tmp") + `; Move-Item ` + psq(out+".tmp") + ` ` + psq(out)
			fakeRunner(t, j, probe)
			t.Cleanup(func() { runPS(t, cleanupScript(j, false), "") })
			runPS(t, startJobScript(j, "S4U", true, tc.cpus), "jit-value")

			var got struct{ Mask, Cargo, Nextest, Cfg string }
			waitReport(t, j, out, &got)
			if got.Mask != strconv.FormatUint(tc.mask, 10) {
				t.Errorf("affinity = %s, want %d", got.Mask, tc.mask)
			}
			if got.Cargo != tc.cargo || got.Nextest != tc.cargo {
				t.Errorf("env = %+v, want %q", got, tc.cargo)
			}
			if got.Cfg != "jit-value" {
				t.Errorf("jit config = %q", got.Cfg)
			}
		})
	}
}

// TestWindowsStartJobOwnCargoHome runs two jobs side by side. The first empties
// its CARGO_HOME, as rust-cache does, and is cleaned up; the second then still
// compiles, and the user's own Cargo home is untouched.
func TestWindowsStartJobOwnCargoHome(t *testing.T) {
	if os.Getenv("RW_WINDOWS_TESTS") == "" {
		t.Skip("set RW_WINDOWS_TESTS=1: registers scheduled tasks on this machine")
	}
	rustup, err := exec.LookPath("rustup.exe")
	if err != nil {
		t.Fatal("needs rustup with a default toolchain: ", err)
	}
	proxy, err := os.ReadFile(rustup)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	user := filepath.Join(root, "user cargo")
	files := map[string][]byte{
		`bin\rustup.exe`: proxy, `bin\cargo.exe`: proxy, `bin\rustc.exe`: proxy,
		"config.toml":              []byte("[net]\nretry = 3\n"),
		`registry\cache\i\a.crate`: []byte("crate"),
		`registry\src\i\a\lib.rs`:  []byte("source"),
	}
	for name, b := range files {
		writeFile(t, filepath.Join(user, name), b)
	}
	t.Setenv("CARGO_HOME", user) // the SSH user's, for the start script

	type report struct {
		Home, Cargo, Rustc, Rustup string
		Config                     bool
		Exit                       int
	}
	probe := func(out string) string {
		return `$r=@{Home=$env:CARGO_HOME; Config=(Test-Path (Join-Path $env:CARGO_HOME 'config.toml'))}
foreach ($n in 'cargo','rustc','rustup') { $r[$n]=[string](Get-Command "$n.exe" -ErrorAction SilentlyContinue).Source }
& rustc.exe --version | Out-Null; $r.Exit=$LASTEXITCODE
$r | ConvertTo-Json | Set-Content -Encoding ascii ` + psq(out+".tmp") + `; Move-Item ` + psq(out+".tmp") + ` ` + psq(out) + "\n"
	}
	start := func(slot int, script string) jobPaths {
		j := jobPaths{
			Runner: "my-ci-cargo-" + strconv.Itoa(slot), RunnerDir: slotDir(filepath.Join(root, "actions runner"), slot),
			WorkRoot: filepath.Join(root, "work root"), Slot: slot, OwnCargo: true,
		}
		fakeRunner(t, j, script)
		t.Cleanup(func() { runPS(t, cleanupScript(j, false), "") })
		// A lost job's leftovers in the slot do not reach the next one.
		writeFile(t, filepath.Join(j.CargoHome(), "bin", "stale.exe"), nil)
		runPS(t, startJobScript(j, "S4U", true, 0), "jit-value")
		if exists(filepath.Join(j.CargoHome(), "bin", "stale.exe")) {
			t.Error("the slot's cargo home was not made afresh")
		}
		return j
	}
	check := func(j jobPaths, out string) {
		t.Helper()
		var got report
		waitReport(t, j, out, &got)
		bin := filepath.Join(j.CargoHome(), "bin")
		want := report{j.CargoHome(), filepath.Join(bin, "cargo.exe"), filepath.Join(bin, "rustc.exe"), filepath.Join(bin, "rustup.exe"), true, 0}
		if got != want {
			t.Errorf("job sees %+v, want %+v", got, want)
		}
	}

	b1, b2, goOn := filepath.Join(root, "b1.json"), filepath.Join(root, "b2.json"), filepath.Join(root, "go")
	b := start(2, probe(b1)+"while (-not (Test-Path "+psq(goOn)+")) { Start-Sleep -Milliseconds 200 }\n"+probe(b2))
	check(b, b1)
	// Copied credentials stay as private as in the user's profile: this user,
	// SYSTEM and administrators only.
	acl := runPS(t, psPrelude+`$me=[Security.Principal.WindowsIdentity]::GetCurrent().User.Value
@((Get-Item -LiteralPath `+psq(filepath.Join(b.CargoHome(), "config.toml"))+`).GetAccessControl().GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier]) | ForEach-Object { $_.IdentityReference.Value } | Where-Object { @($me,'S-1-5-18','S-1-5-32-544') -notcontains $_ }).Count
`, "")
	if strings.TrimSpace(acl) != "0" {
		t.Errorf("other accounts can reach the job's cargo home: %s", acl)
	}

	a1, emptied := filepath.Join(root, "a1.json"), filepath.Join(root, "emptied.json")
	a := start(1, probe(a1)+`Get-ChildItem $env:CARGO_HOME -Force | Remove-Item -Recurse -Force
@{Left=@(Get-ChildItem $env:CARGO_HOME -Force).Count} | ConvertTo-Json | Set-Content -Encoding ascii `+psq(emptied+".tmp")+`; Move-Item `+psq(emptied+".tmp")+` `+psq(emptied))
	check(a, a1)
	var left struct{ Left int }
	waitReport(t, a, emptied, &left)
	if left.Left != 0 {
		t.Fatalf("the job could not empty its own cargo home: %d left", left.Left)
	}
	runPS(t, cleanupScript(a, false), "")
	if exists(a.CargoHome()) {
		t.Error("the job's cargo home outlived it")
	}

	writeFile(t, goOn, nil)
	check(b, b2)
	for name, want := range files {
		if got, err := os.ReadFile(filepath.Join(user, name)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("the user's %s changed: %v", name, err)
		}
	}
}

// A machine without Rust runs jobs too, with an empty Cargo home.
func TestWindowsStartJobWithoutRust(t *testing.T) {
	if os.Getenv("RW_WINDOWS_TESTS") == "" {
		t.Skip("set RW_WINDOWS_TESTS=1: registers scheduled tasks on this machine")
	}
	root := t.TempDir()
	t.Setenv("CARGO_HOME", filepath.Join(root, "missing"))
	j := jobPaths{Runner: "my-ci-no-rust", RunnerDir: filepath.Join(root, "runner"), WorkRoot: filepath.Join(root, "work"), OwnCargo: true}
	out := filepath.Join(root, "report.json")
	fakeRunner(t, j, `@{Home=$env:CARGO_HOME; Bins=@(Get-ChildItem (Join-Path $env:CARGO_HOME 'bin')).Count} | ConvertTo-Json | Set-Content -Encoding ascii `+psq(out+".tmp")+`; Move-Item `+psq(out+".tmp")+` `+psq(out))
	t.Cleanup(func() { runPS(t, cleanupScript(j, false), "") })
	runPS(t, startJobScript(j, "S4U", true, 0), "jit-value")
	var got struct {
		Home string
		Bins int
	}
	waitReport(t, j, out, &got)
	if got.Home != j.CargoHome() || got.Bins != 0 {
		t.Errorf("job sees %+v", got)
	}
}

// fakeRunner installs a runner whose run.cmd runs the given PowerShell.
func fakeRunner(t *testing.T, j jobPaths, script string) {
	t.Helper()
	writeFile(t, filepath.Join(j.RunnerDir, "probe.ps1"), []byte(script))
	writeFile(t, filepath.Join(j.RunnerDir, "run.cmd"), []byte("@powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"%~dp0probe.ps1\"\r\n"))
}

// waitReport reads the JSON the fake runner of j writes to path.
func waitReport(t *testing.T, j jobPaths, path string, into any) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, into); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(j.Log())
			t.Fatalf("the runner did not report; log: %s", log)
		}
	}
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The CPUs chosen where a machine has cores of different classes.
func TestWindowsStartJobPrefersEfficientCPUs(t *testing.T) {
	// Intel Core Ultra 9 185H: its efficiency cores are 2-9, 20 and 21.
	ultra := "0,1,10,11,12,13,14,15,16,17,18,19 | ForEach-Object { $cls[$_]=1 }; 2,3,4,5,6,7,8,9,20,21 | ForEach-Object { $cls[$_]=0 }\n"
	for name, tc := range map[string]struct {
		classes    string
		cpus, have int
		mask       uint64
	}{
		"efficiency cores":          {ultra, 10, 22, 0x3003FC},
		"some efficiency cores":     {ultra, 3, 22, 0x300200},
		"and then performance ones": {ultra, 12, 22, 0x3C03FC},
		"classes unknown":           {"", 2, 8, 0xC0},
	} {
		t.Run(name, func(t *testing.T) {
			script := psPrelude + "$cls=@{}\n" + tc.classes + "$cpus=" + strconv.Itoa(tc.cpus) + "; $have=" + strconv.Itoa(tc.have) + "\n" + cpuMaskSnippet + "[string]$mask\n"
			if got := strings.TrimSpace(runPS(t, script, "")); got != strconv.FormatUint(tc.mask, 10) {
				t.Errorf("mask = %s, want %d", got, tc.mask)
			}
		})
	}
	// The classes come from Windows: every CPU of this machine must have one.
	out := runPS(t, psPrelude+cpuClassesSnippet+"[string]$cls.Count\n", "")
	if got := strings.TrimSpace(out); got != strconv.Itoa(runtime.NumCPU()) {
		t.Errorf("classes for %s CPUs, want %d", got, runtime.NumCPU())
	}
}

func runPS(t *testing.T, script, stdin string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "s.ps1")
	if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", f)
	c.Stdin = strings.NewReader(stdin)
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, b)
	}
	return string(b)
}
