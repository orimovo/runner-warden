package tartvm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// newGuestHost is a host whose guest scripts run for real in home, with only
// launchctl faked.
func newGuestHost(t *testing.T, home string, slots int) *Host {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "launchctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // the fake must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := os.MkdirAll(filepath.Join(home, "rw", "main", "template", "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	h := newTestHost(t, &fakeMac{}, time.Unix(1_800_000_000, 0))
	h.cfg.Cmd, h.cfg.Slots = shGuest{home: home}, slots
	h.up.Store(true)
	return h
}

// startIn starts a runner and returns the real dir its launchd job runs in.
func startIn(t *testing.T, h *Host, home, runner string) string {
	t.Helper()
	if _, err := h.Start(context.Background(), core.RunnerSpec{Name: runner, JITConfig: "x"}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Readlink(filepath.Join(home, "rw", "main", "runners", runner))
	if err != nil {
		t.Fatal(err)
	}
	plist, err := os.ReadFile(filepath.Join(dir, "job.plist")) //nolint:gosec // a path in the test's temp dir
	if err != nil || !strings.Contains(string(plist), "<string>"+dir+"</string>") {
		t.Fatalf("the job must run at the slot's own path: %v\n%s", err, plist)
	}
	if h.cfg.Slots > 1 && !strings.Contains(string(plist), "<string>"+dir+"/cargo</string>") {
		t.Fatalf("CARGO_HOME must be the slot's:\n%s", plist)
	}
	return dir
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// Caches match on absolute paths: jobs reuse a slot's path, never its files,
// and never the path of a job still running.
func TestJobsReuseASlotPathButNothingInIt(t *testing.T) {
	home := t.TempDir()
	h := newGuestHost(t, home, 2)
	ctx := context.Background()
	a, b := startIn(t, h, home, runnerA), startIn(t, h, home, runnerB)
	if a == b {
		t.Fatal("two running jobs share a dir")
	}
	for _, d := range []string{a, b} {
		if err := os.WriteFile(filepath.Join(d, "left"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Cleanup(ctx, runnerA); err != nil || exists(a) || !exists(filepath.Join(b, "left")) {
		t.Fatalf("cleanup removes its own job's dir only: %v", err)
	}
	// A restarted daemon knows from the guest which slots are taken.
	h = newGuestHost(t, home, 2)
	if c := startIn(t, h, home, "rw-ci-h1-0000cccc"); c != a || exists(filepath.Join(c, "left")) {
		t.Fatalf("got %s, want an empty %s", c, a)
	}
}

func TestSlotsLeftBehind(t *testing.T) {
	home := t.TempDir()
	h := newGuestHost(t, home, 1)
	a := startIn(t, h, home, runnerA)
	// Its cleanup failed, so the link still holds the slot: use another.
	b := startIn(t, h, home, runnerB)
	if b == a {
		t.Fatal("took a held slot")
	}
	// A link without its dir, or a dir without a link, holds nothing.
	if err := os.RemoveAll(a); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a, "_work"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, "rw", "main", "runners", runnerA)); err != nil {
		t.Fatal(err)
	}
	if c := startIn(t, h, home, "rw-ci-h1-0000cccc"); c != a || exists(filepath.Join(c, "_work")) {
		t.Fatalf("got %s, want an empty %s", c, a)
	}
}

// A runner started before slots has a real dir. A link to anywhere but a slot
// is removed without touching its target.
func TestCleanupOfOtherRunnerDirs(t *testing.T) {
	home := t.TempDir()
	h := newGuestHost(t, home, 2)
	runners, other := filepath.Join(home, "rw", "main", "runners"), filepath.Join(home, "other")
	for _, d := range []string{filepath.Join(runners, runnerA, "_work"), other} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, filepath.Join(runners, runnerB)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{runnerA, runnerB} {
		if err := h.Cleanup(context.Background(), r); err != nil || exists(filepath.Join(runners, r)) {
			t.Fatalf("%s: %v", r, err)
		}
	}
	if !exists(other) {
		t.Fatal("followed a link out of the slots")
	}
}

// A process that outlived its job must not write into the next one's dir. This
// one names the slot only in its environment.
func TestCleanupKillsWhatTheJobLeftRunning(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs macOS ps -E")
	}
	home := t.TempDir()
	h := newGuestHost(t, home, 2)
	a, b := startIn(t, h, home, runnerA), startIn(t, h, home, runnerB)
	// Not a system binary: ps does not show the environment of those.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemon := func(dir string) chan struct{} {
		c := exec.Command(self, "-test.run=TestHelperDaemon")
		c.Env = []string{"RW_TEST_DAEMON=1", "GITHUB_WORKSPACE=" + dir + "/_work/r/r"}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill() })
		done := make(chan struct{})
		go func() { _ = c.Wait(); close(done) }()
		return done
	}
	mine, others := daemon(a), daemon(b)
	if err := h.Cleanup(context.Background(), runnerA); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mine:
	case <-time.After(5 * time.Second):
		t.Fatal("the job's daemon still runs")
	}
	select {
	case <-others:
		t.Fatal("killed another job's process")
	default:
	}
}

func TestHelperDaemon(*testing.T) {
	if os.Getenv("RW_TEST_DAEMON") != "" {
		time.Sleep(time.Minute)
	}
}
