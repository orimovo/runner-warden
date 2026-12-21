package winvm

import (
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
			if err := os.MkdirAll(j.RunnerDir, 0o755); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(root, "report.json")
			probe := `@{Mask=[string][uint64](Get-Process -Id $PID).ProcessorAffinity.ToInt64(); Cargo=[string]$env:CARGO_BUILD_JOBS; Nextest=[string]$env:NEXTEST_TEST_THREADS; Cfg=$env:ACTIONS_RUNNER_INPUT_JITCONFIG} | ConvertTo-Json | Set-Content -Encoding ascii ` + psq(out+".tmp") + `; Move-Item ` + psq(out+".tmp") + ` ` + psq(out)
			if err := os.WriteFile(filepath.Join(j.RunnerDir, "probe.ps1"), []byte(probe), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(j.RunnerDir, "run.cmd"), []byte("@powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"%~dp0probe.ps1\"\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { runPS(t, cleanupScript(j, false), "") })
			runPS(t, startJobScript(j, "S4U", true, tc.cpus), "jit-value")

			var got struct{ Mask, Cargo, Nextest, Cfg string }
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
				if b, err := os.ReadFile(out); err == nil {
					if err := json.Unmarshal(b, &got); err != nil {
						t.Fatal(err)
					}
					break
				}
				if time.Now().After(deadline) {
					log, _ := os.ReadFile(j.Log())
					t.Fatalf("the runner did not report; log: %s", log)
				}
			}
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
