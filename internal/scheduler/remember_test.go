package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/admission"
	"github.com/orimovo/runner-warden/internal/core"
)

func imageRules() func(*Options) {
	return costRules(
		admission.Rule{Match: "*/*/*/big", Mem: 4 * gib, Image: "rust"},
		admission.Rule{Match: "*/*/*/small", Mem: 2 * gib, Image: "node"},
	)
}

// restart returns a new scheduler's harness that was told what the old one
// still had waiting.
func restart(t *testing.T, old *harness) *harness {
	t.Helper()
	h := newHarness(t, imageRules())
	h.s.Remember(old.s.Waiting())
	return h
}

func TestPlaceholderAfterRestartKeepsTheJobsRule(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true) // held: no runner yet
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))

	h := restart(t, old)
	h.stats(l, 1, 0)
	h.tick(50 * time.Second)
	if h.nStarts() != 1 || h.run.starts[0].Image != "rust" {
		t.Fatalf("starts=%+v", h.run.starts)
	}
	if h.free() != 6*gib {
		t.Fatalf("free=%d", h.free())
	}
}

func TestRememberedJobIsNotReusedOnceGitHubReportsItAgain(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	j := old.job("a", "big")
	old.assign(l, j)

	h := restart(t, old)
	h.assign(l, j)
	if n := len(h.s.Waiting()); n != 1 {
		t.Fatalf("waiting=%d", n)
	}
}

func TestRememberedJobsAreDroppedWhenNothingIsAssigned(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))

	h := restart(t, old)
	h.stats(l, 0, 0) // cancelled while the daemon was down
	h.tick(time.Second)
	if n := len(h.s.Waiting()); n != 0 {
		t.Fatalf("waiting=%d", n)
	}
}

func TestWaitingSurvivesASecondRestart(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))
	old.assign(l, old.job("a", "small"))

	got := restart(t, restart(t, old)).s.Waiting()
	if len(got) != 2 || got[0].Job.Name != "big" || got[1].Job.Name != "small" || got[0].Lane != 1 {
		t.Fatalf("waiting=%+v", got)
	}
}

func TestNewJobWithStaleStatsKeepsRememberedOne(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))

	h := restart(t, old)
	h.s.Drain(true)
	h.stats(l, 1, 0)
	h.assign(l, newID(h.job("a", "other"))) // before the statistics count it
	h.tick(time.Second)
	if got := names(h); got != "other,big" {
		t.Fatalf("waiting=%s", got)
	}
}

func TestSecondRestartKeepsAPlaceholdersIdentity(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))

	h := restart(t, old)
	h.stats(l, 1, 0)
	h.tick(50 * time.Second)
	if h.phantoms() != 1 || names(h) != "big" {
		t.Fatalf("phantoms=%d waiting=%s", h.phantoms(), names(h))
	}
}

func TestPlaceholderReplacedByAnotherJobGivesItsIdentityBack(t *testing.T) {
	old := newHarness(t, imageRules())
	old.s.Drain(true)
	l := lane("a", 1)
	old.assign(l, old.job("a", "big"))

	h := restart(t, old)
	h.stats(l, 1, 0)
	h.tick(50 * time.Second)
	small := newID(h.job("a", "small"))
	h.assign(l, small) // takes the placeholder and its runner
	h.stats(l, 2, 0)
	h.tick(50 * time.Second)
	small.RunnerName = "rn-" + h.run.starts[0].Key
	h.s.Started(l.ScaleSetKey, l.Lane, small)
	h.wait()
	h.stats(l, 2, 1)
	if n := h.nStarts(); n != 2 || h.run.starts[1].Image != "rust" {
		t.Fatalf("starts=%+v", h.run.starts)
	}
}

func names(h *harness) string {
	var out []string
	for _, j := range h.s.Waiting() {
		out = append(out, j.Job.Name)
	}
	return strings.Join(out, ",")
}

// newID keeps a job made after the restart apart from the ones before it: each
// harness numbers its jobs from the start.
func newID(j core.Job) core.Job {
	j.JobID += "-new"
	return j
}
