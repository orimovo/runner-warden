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
		cpus    int
		mask    uint64
		cargo   string
		visible string
	}{
		"no limit":          {0, all, "", strconv.Itoa(n)},
		"last cpu only":     {1, last, "1", "1"},
		"more than it has":  {n + 1, all, "", strconv.Itoa(n)},
		"all but the first": {n - 1, all &^ 1, strconv.Itoa(n - 1), strconv.Itoa(n - 1)},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			// A space in the path: the command line must keep its quoting.
			j := jobPaths{Runner: "my-ci-cpu-" + strconv.Itoa(tc.cpus), RunnerDir: filepath.Join(root, "actions runner"), WorkRoot: filepath.Join(root, "work root")}
			if err := os.MkdirAll(j.RunnerDir, 0o755); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(root, "report.json")
			probe := `@{Mask=[string][uint64](Get-Process -Id $PID).ProcessorAffinity.ToInt64(); Cargo=[string]$env:CARGO_BUILD_JOBS; Nextest=[string]$env:NEXTEST_TEST_THREADS; Visible=$env:NUMBER_OF_PROCESSORS; Cfg=$env:ACTIONS_RUNNER_INPUT_JITCONFIG} | ConvertTo-Json | Set-Content -Encoding ascii ` + psq(out+".tmp") + `; Move-Item ` + psq(out+".tmp") + ` ` + psq(out)
			if err := os.WriteFile(filepath.Join(j.RunnerDir, "probe.ps1"), []byte(probe), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(j.RunnerDir, "run.cmd"), []byte("@powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"%~dp0probe.ps1\"\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { runPS(t, cleanupScript(j, false), "") })
			runPS(t, startJobScript(j, "S4U", true, tc.cpus), "jit-value")

			var got struct{ Mask, Cargo, Nextest, Visible, Cfg string }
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
			if got.Cargo != tc.cargo || got.Nextest != tc.cargo || got.Visible != tc.visible {
				t.Errorf("env = %+v, want %q and %q", got, tc.cargo, tc.visible)
			}
			if got.Cfg != "jit-value" {
				t.Errorf("jit config = %q", got.Cfg)
			}
		})
	}
}

func runPS(t *testing.T, script, stdin string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "s.ps1")
	if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", f)
	c.Stdin = strings.NewReader(stdin)
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, b)
	}
}
