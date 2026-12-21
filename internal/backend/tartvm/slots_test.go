package tartvm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

const (
	runnerA = "rw-ci-h1-0000aaaa"
	runnerB = "rw-ci-h1-0000bbbb"
)

// lockedMac is a diskMac several goroutines may call.
type lockedMac struct {
	mu sync.Mutex
	f  *diskMac
}

func (l *lockedMac) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Command(ctx, cmd, stdin)
}

func newSlotsHost(t *testing.T) (*Host, *diskMac) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	f := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tools: toolLine("a/1", 20, now, now)}
	h := newDiskHost(t, f, now, DiskPolicy{ToolCacheMax: 10 * gb, ToolCacheTarget: 8 * gb})
	h.cfg.Cmd = &lockedMac{f: f}
	h.cfg.Slots = 2
	if err := h.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h, f
}

// Shared caches are touched only while no other job runs: not when a second
// job starts, and not when the first of two finishes.
func TestSharedCachesAreLeftAloneWhileAnotherJobRuns(t *testing.T) {
	h, f := newSlotsHost(t)
	ctx := context.Background()
	prunes := func() bool { return strings.Contains(f.calls[len(f.calls)-1].stdin, "DerivedData") }
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runnerA, JITConfig: "x"}); err != nil || !prunes() {
		t.Fatalf("the first job may clear caches: %v", err)
	}
	if _, err := h.Start(ctx, core.RunnerSpec{Name: runnerB, JITConfig: "x"}); err != nil || prunes() {
		t.Fatalf("the second must not clear them under the first: %v", err)
	}
	f.removed = nil
	if err := h.Cleanup(ctx, runnerA); err != nil || len(f.removed) != 0 {
		t.Fatalf("trimmed under a running job: %v %v", err, f.removed)
	}
	if err := h.Cleanup(ctx, runnerB); err != nil || len(f.removed) == 0 {
		t.Fatalf("the last job's cleanup trims: %v %v", err, f.removed)
	}
}

// Jobs that can overlap never share a CARGO_HOME; a lone job keeps the guest's.
func TestOverlappingJobsGetTheirOwnCargoHome(t *testing.T) {
	h, f := newSlotsHost(t)
	for _, slots := range []int{1, 2} {
		h.cfg.Slots = slots
		if _, err := h.Start(context.Background(), core.RunnerSpec{Name: runnerA, JITConfig: "x"}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(f.calls[len(f.calls)-1].stdin, "<key>CARGO_HOME</key>"); got != (slots > 1) {
			t.Fatalf("%d slots: own cargo home = %v", slots, got)
		}
	}
}

// The script runs for real: what one job deletes from its copy stays in the
// guest user's, and a guest without a cargo home still gets an empty one.
func TestCargoHomeIsACopy(t *testing.T) {
	home := t.TempDir()
	shared := filepath.Join(home, ".cargo", "bin", "cargo-nextest")
	run := func(job string) string {
		t.Helper()
		d := filepath.Join(home, job)
		cmd := exec.Command("/bin/sh", "-c", "set -e\nJOBPATH=/usr/bin\n"+cargoHomeScript+`printf %s "$JOBPATH"`)
		cmd.Env = []string{"HOME=" + home, "D=" + d, "PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil || !strings.HasPrefix(string(out), d+"/cargo/bin:") {
			t.Fatalf("PATH %q: %v", out, err)
		}
		return filepath.Join(d, "cargo")
	}
	if _, err := os.Stat(run("empty")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(run("job"), "bin", "cargo-nextest")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatal(err)
	}
}

func TestJobsStartAndFinishTogether(t *testing.T) {
	h, _ := newSlotsHost(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, n := range []string{runnerA, runnerB} {
		wg.Go(func() {
			hd, err := h.Start(ctx, core.RunnerSpec{Name: n, JITConfig: "x"})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := h.Stats(ctx, hd); err != nil {
				t.Error(err)
			}
			if err := h.Cleanup(ctx, n); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if !h.idle() || !h.Accepting() {
		t.Fatal("a finished job still holds the VM")
	}
}

// Stats runs for real with ps and launchctl faked: with several slots each
// runner gets its own process tree plus what names its dir (a detached daemon
// does in its environment, which only ps -E shows), with one slot the
// whole guest.
func TestStatsCountsEachJobOnItsOwn(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil { //nolint:gosec // the fakes must be executable
			t.Fatal(err)
		}
	}
	// 30 is listed before its parent 20; 40 was reparented but names A's dir.
	write("ps", `case "$*" in
*pid=*) case " $* " in *" -E "*) echo "60 1 0:05.00 7 java GradleDaemon GITHUB_WORKSPACE=/Users/a/rw/main/runners/`+runnerB+`/_work/r/r" ;; esac
cat <<'P'
    1     0  10:00.00  1000 /sbin/launchd
   30    20   0:03.00    30 rustc --crate-name x
   20    10   0:02.00    20 cargo build
   10     1   0:01.00    10 /bin/sh -c run
   40     1   1:00.00    40 /Users/a/rw/main/runners/`+runnerA+`/_work/helper
   41    40   0:04.00     1 child
   50     1   0:07.00   500 /bin/sh -c run
P
;;
*time=*) printf '10:00.00\n0:07.00\n' ;;
*rss=*) printf '1000\n500\n' ;;
esac
`)
	write("launchctl", `case "$*" in
*`+runnerA+`) printf '\tstate = running\n\tpid = 10\n' ;;
*`+runnerB+`) printf '\tstate = running\n\tpid = 50\n' ;;
*) exit 113 ;;
esac
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	h := newTestHost(t, &fakeMac{}, time.Unix(1_800_000_000, 0))
	h.cfg.Cmd = shGuest{home: home}
	for _, c := range []struct {
		slots  int
		runner string
		alive  bool
		cpu    float64
		mem    int64
	}{
		{2, runnerA, true, 70, 101 * 1024},
		{2, runnerB, true, 12, 507 * 1024},
		{2, "rw-ci-h1-0000cccc", false, 0, 0}, // no job left
		{1, runnerA, true, 607, 1500 * 1024},
	} {
		h.cfg.Slots = c.slots
		u, err := h.Stats(context.Background(), core.Handle{RunnerName: c.runner})
		if err != nil || u.Alive != c.alive || u.CPUSeconds != c.cpu || u.MemCurrent != c.mem {
			t.Errorf("%+v: got %+v %v", c, u, err)
		}
	}
}
