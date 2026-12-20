package tartvm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// The setup script runs before the job's launchd job is bootstrapped, and the
// job gets the login-shell PATH.
func TestStartRunsSetupFirstAndPassesLoginPath(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeMac{guestAt: now, version: "2.400.0"}
	h := newTestHost(t, f, now)
	h.cfg.Setup = "brew install rustup\n"
	ctx := context.Background()
	_ = h.Probe(ctx)
	f.calls = nil
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU"}); err != nil {
		t.Fatal(err)
	}
	setup, start := -1, -1
	for i, c := range f.calls {
		if strings.Contains(c.stdin, "brew install rustup") {
			setup = i
		}
		if strings.Contains(c.stdin, "launchctl bootstrap") {
			start = i
		}
	}
	if setup < 0 || start < 0 || setup > start {
		t.Fatalf("setup call %d, start call %d", setup, start)
	}
	last := f.calls[start].stdin
	if !strings.Contains(last, "<key>PATH</key><string>$JOBPATH</string>") || !strings.Contains(last, "JOBPATH=$(/bin/zsh -l") {
		t.Error("the job must get the login-shell PATH")
	}
}

func TestNoSetupCallWithoutScript(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeMac{guestAt: now, version: "2.400.0"}
	h := newTestHost(t, f, now)
	if err := h.ensureSetup(context.Background()); err != nil || len(f.calls) != 0 {
		t.Fatalf("%d calls, %v", len(f.calls), err)
	}
}

// setupScript runs for real: once per script, again when it changes, and a
// failure leaves no marker and reports the output's tail.
func TestSetupScriptRunsOncePerScript(t *testing.T) {
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("needs /bin/zsh")
	}
	home := t.TempDir()
	h := &Host{cfg: Config{Instance: "main"}}
	run := func(script string) (string, string, error) {
		cmd := exec.Command("/bin/sh", "-s")
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader("set -u\n" + h.setupScript(script))
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		err := cmd.Run()
		return strings.TrimSpace(out.String()), errs.String(), err
	}
	count := filepath.Join(home, "count")
	script := "echo x >> " + count + "\necho \"$HOME\" > /dev/null\n"
	for i, want := range []string{"ran", "current"} {
		if out, errs, err := run(script); err != nil || out != want {
			t.Fatalf("run %d: %q %q %v", i, out, errs, err)
		}
	}
	if b, _ := readTemp(count); string(b) != "x\n" {
		t.Fatalf("ran %q", b)
	}
	if out, _, err := run(script + "echo y\n"); err != nil || out != "ran" {
		t.Fatalf("edited script: %q %v", out, err)
	}
	marker := filepath.Join(home, "rw", "main", "setup.sha")
	before, _ := readTemp(marker)
	_, errs, err := run("echo broke-here\nfalse\necho after\n")
	if err == nil || !strings.Contains(errs, "broke-here") || strings.Contains(errs, "after") {
		t.Fatalf("failure: %q %v", errs, err)
	}
	if after, _ := readTemp(marker); string(after) != string(before) {
		t.Fatal("a failed setup must not move the marker")
	}
}

// jobPathScript keeps a PATH that would break the plist out of it.
func TestJobPathFallsBackOnUnsafePath(t *testing.T) {
	for _, tc := range []struct{ fake, want string }{
		{"/opt/homebrew/opt/rustup/bin:/usr/bin", "/opt/homebrew/opt/rustup/bin:/usr/bin"},
		{"/a&b:/usr/bin", "/usr/bin:/bin:/usr/sbin:/sbin"},
		{"", "/usr/bin:/bin:/usr/sbin:/sbin"},
	} {
		dir := t.TempDir()
		zsh := filepath.Join(dir, "zsh")
		if err := os.WriteFile(zsh, []byte("#!/bin/sh\nprintf %s '"+tc.fake+"'\n"), 0o700); err != nil { //nolint:gosec // the fake zsh must be executable
			t.Fatal(err)
		}
		script := strings.Replace(jobPathScript, "/bin/zsh", zsh, 1) + `printf %s "$JOBPATH"`
		out, err := exec.Command("/bin/sh", "-c", "set -u\n"+script).Output()
		if err != nil || string(out) != tc.want {
			t.Errorf("%q: got %q %v", tc.fake, out, err)
		}
	}
}

func readTemp(path string) ([]byte, error) {
	return os.ReadFile(path) //nolint:gosec // a path under the test's temp dir
}

// A failing macos.setup is shown in status and not run again until its
// backoff has passed, so jobs do not each wait on it.
func TestSetupFailureBacksOff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &setupFake{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, fail: true}
	h := newTestHost(t, &f.fakeMac, now)
	h.cfg.Cmd = f
	h.repairs.Now = func() time.Time { return now }
	h.cfg.Setup = "brew install rustup\n"
	ctx := context.Background()
	if err := h.ensureSetup(ctx); err == nil {
		t.Fatal("setup failure is an error")
	}
	r, _ := h.repairs.Get("mac", core.StepMacSetup)
	if r.State != core.RepairFailed || !strings.Contains(r.Error, "brew: not found") {
		t.Fatalf("%+v", r)
	}
	if err := h.ensureSetup(ctx); err == nil || f.runs != 1 {
		t.Fatalf("backoff: %d runs, %v", f.runs, err)
	}
	now = now.Add(time.Minute)
	f.fail = false
	if err := h.ensureSetup(ctx); err != nil || f.runs != 2 {
		t.Fatalf("retried: %d runs, %v", f.runs, err)
	}
	if r := h.Repairs(); len(r) != 1 || r[0].State != core.RepairOK {
		t.Fatalf("%+v", r)
	}
}

type setupFake struct {
	fakeMac
	fail bool
	runs int
}

func (f *setupFake) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	if strings.Contains(stdin, "setup.sha") {
		f.runs++
		if f.fail {
			return "", "brew: not found", 127, nil
		}
		return "ran\n", "", 0, nil
	}
	return f.fakeMac.Command(ctx, cmd, stdin)
}
