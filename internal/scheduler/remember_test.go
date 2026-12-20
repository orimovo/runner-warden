package scheduler

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/admission"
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
