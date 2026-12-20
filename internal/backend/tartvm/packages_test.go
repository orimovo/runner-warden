package tartvm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
)

func TestWantedPackages(t *testing.T) {
	all := []config.MacPackage{{Name: "base"}, {Name: "rustup", OnDemand: true}, {Name: "cmake", OnDemand: true}}
	want, unknown := wantedPackages(all, []string{"rustup", "nope"})
	if len(want) != 2 || want[0].Name != "base" || want[1].Name != "rustup" || len(unknown) != 1 || unknown[0] != "nope" {
		t.Fatalf("%+v %v", want, unknown)
	}
}

// The script runs for real: a package whose check exists is skipped, a
// missing one is installed once, and a script that leaves check missing fails.
func TestPackagesScriptRuns(t *testing.T) {
	home := t.TempDir()
	h := &Host{cfg: Config{Instance: "main"}}
	ps := []config.MacPackage{
		{Name: "there", Check: "~/there", Script: "exit 1"},
		{Name: "tool", Check: "~/bin/tool", Script: "mkdir -p ~/bin && touch ~/bin/tool && echo x >> ~/count"},
		{Name: "broken", Check: "~/never", Script: "true"},
	}
	if err := os.WriteFile(filepath.Join(home, "there"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		cmd := exec.Command("/bin/sh", "-s")
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader("set -u\n" + h.packagesScript(ps))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return string(out)
	}
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("needs /bin/zsh")
	}
	out := run()
	for _, want := range []string{"present there", "installed tool", "failed broken"} {
		if !strings.Contains(out, want) {
			t.Fatalf("%q lacks %q", out, want)
		}
	}
	if out := run(); !strings.Contains(out, "present tool") {
		t.Fatalf("installed once: %q", out)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "count")); string(b) != "x\n" { //nolint:gosec // test temp dir
		t.Fatalf("ran %q", b)
	}
}

// A job's repo tools are installed in the guest before its runner starts.
func TestStartInstallsRepoTools(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeMac{guestAt: now, version: "2.400.0"}
	h := newTestHost(t, f, now)
	h.cfg.Packages = []config.MacPackage{{Name: "rustup", Check: "~/.cargo/bin/rustup", Script: "brew install rustup", OnDemand: true}}
	ctx := context.Background()
	_ = h.Probe(ctx)
	f.calls = nil
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU", Tools: []string{"rustup"}}); err != nil {
		t.Fatal(err)
	}
	pkg, start := -1, -1
	for i, c := range f.calls {
		if strings.Contains(c.stdin, "brew install rustup") {
			pkg = i
		}
		if strings.Contains(c.stdin, "launchctl bootstrap") {
			start = i
		}
	}
	if pkg < 0 || start < 0 || pkg > start {
		t.Fatalf("package call %d, start call %d", pkg, start)
	}
	f.calls = nil
	_ = h.Cleanup(ctx, runner)
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runner, JITConfig: "SkVU"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c.stdin, "brew install rustup") {
			t.Fatal("an on_demand package is only for repos that name it")
		}
	}
}

// Package installs are an operation a restart waits for; while one waits
// the job starts without them.
func TestPackagesAreGuarded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeMac{guestAt: now, version: "2.400.0"}
	h := newTestHost(t, f, now)
	h.cfg.Packages = []config.MacPackage{{Name: "rustup", Check: "~/.cargo/bin/rustup", Script: "brew install rustup"}}
	refuse := true
	var began []string
	h.cfg.Guard = func(name string) (func(), error) {
		if refuse {
			return nil, errors.New("restarting")
		}
		began = append(began, name)
		return func() {}, nil
	}
	h.ensurePackages(context.Background(), nil)
	if len(f.calls) != 0 {
		t.Fatal("no install while a restart waits")
	}
	refuse = false
	h.ensurePackages(context.Background(), nil)
	if len(f.calls) != 1 || len(began) != 1 || began[0] != "mac packages" {
		t.Fatalf("installed under the guard: %v %d", began, len(f.calls))
	}
}
