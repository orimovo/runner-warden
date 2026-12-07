package scheduler

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/admission"
	"github.com/orimovo/runner-warden/internal/core"
)

// parkOnto has GitHub hand parked runner g a job other than the one it was
// promoted for, as it may: GitHub, not the daemon, picks which queued job of
// the scale set an idle runner runs.
func (h *harness) parkOnto(l LaneKey, g Grant, j core.Job) {
	h.t.Helper()
	if !g.Parked {
		h.t.Fatalf("runner %s is not parked", g.Key)
	}
	j.RunnerName = "rn-" + g.Key
	h.s.Started(l.ScaleSetKey, l.Lane, j)
	h.wait()
	if got := h.state(j.JobID); got != StateParked {
		h.t.Fatalf("%s state=%s, want parked", j.JobID, got)
	}
}

// lastStart is the most recent runner start.
func (h *harness) lastStart() Grant {
	h.t.Helper()
	h.run.mu.Lock()
	defer h.run.mu.Unlock()
	if len(h.run.starts) == 0 {
		h.t.Fatal("no runner started")
	}
	return h.run.starts[len(h.run.starts)-1]
}

// A parked job is already running: its timeout-minutes is ticking while it
// waits in the hook. Held jobs are still queued at GitHub, where waiting costs
// them nothing. So memory that frees up goes to the parked job first, even
// when held jobs are older — otherwise a short job GitHub happened to hand a
// parked runner waits behind them until it times out (Isolink run
// 47721265679: a 5-minute paths-filter job sat 7 minutes in the hook).
func TestParkedJobTakesFreedMemoryBeforeOlderHeldJobs(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		twoLaneOpts(o)
		o.Budget = 9*gib + gib/2
		o.Costs = []admission.Rule{heavy("fill", 9*gib), heavy("big", 8*gib), heavy("filter", 2*gib)}
	})
	f := h.assign(lane("a", 1), h.job("a", "fill"))
	fr := h.begin(lane("a", 1), f)
	h.assign(lane("a", 1), h.job("a", "big"))
	h.assign(lane("a", 2), h.job("a", "big"))
	h.tick(3 * time.Minute) // every lane held past hol_grace: one parked promotion
	short := h.job("a", "filter")
	h.parkOnto(lane("a", 1), h.lastStart(), short)

	h.done(lane("a", 1), f, fr, "succeeded")

	if got := h.state(short.JobID); got != StateStarted {
		t.Fatalf("parked job state=%s after memory freed, want granted", got)
	}
	// Only its 2GiB was taken: no held job got an 8GiB runner ahead of it.
	if got, want := h.free(), 7*gib+gib/2; got != want {
		t.Fatalf("free=%d, want %d", got, want)
	}
}

// Among parked jobs, the one that has been running longest is closest to its
// timeout, so it is granted first.
func TestOldestParkedJobIsGrantedFirst(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		twoLaneOpts(o)
		o.Budget = 9*gib + gib/2
		o.Costs = []admission.Rule{heavy("fill", 9*gib), heavy("big", 8*gib), heavy("filter", 2*gib), heavy("lint", 2*gib)}
	})
	f := h.assign(lane("a", 1), h.job("a", "fill"))
	fr := h.begin(lane("a", 1), f)
	h.assign(lane("a", 1), h.job("a", "big"))
	h.assign(lane("a", 2), h.job("a", "big"))
	// late is queued first, so by age alone it would win; it is started last.
	late := h.assign(lane("a", 2), h.job("a", "filter"))
	h.tick(3 * time.Minute)
	early := h.job("a", "lint")
	h.parkOnto(lane("a", 1), h.lastStart(), early)

	// The held jobs get another parked runner, and a minute later GitHub
	// hands it another short job.
	h.tick(time.Minute)
	h.parkOnto(lane("a", 2), h.lastStart(), late)

	// When fill ends, leave room for only one of them (2GiB of the 9.5GiB).
	h.s.locked(func() { h.s.led.SetExternal(gib*7 + gib/2) })
	h.done(lane("a", 1), f, fr, "succeeded")

	if got := h.state(early.JobID); got != StateStarted {
		t.Fatalf("earlier parked job state=%s, want granted", got)
	}
	if got := h.state(late.JobID); got != StateParked {
		t.Fatalf("later parked job state=%s, want parked", got)
	}
}

// A parked job that can never fit must not stop everything else.
func TestParkedJobThatNeverFitsDoesNotHoldOthers(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		twoLaneOpts(o)
		o.Costs = []admission.Rule{heavy("fill", 9*gib), heavy("big", 8*gib), heavy("huge", 64*gib)}
	})
	f := h.assign(lane("a", 1), h.job("a", "fill"))
	fr := h.begin(lane("a", 1), f)
	h.assign(lane("a", 1), h.job("a", "big"))
	h.assign(lane("a", 2), h.job("a", "big"))
	h.tick(3 * time.Minute)
	h.parkOnto(lane("a", 1), h.lastStart(), h.job("a", "huge"))

	h.done(lane("a", 1), f, fr, "succeeded")

	// A big job's 8GiB went out (to its re-promoted parked runner).
	if got, want := h.free(), 2*gib; got != want {
		t.Fatalf("free=%d, want %d: the parked job that can never fit held everything", got, want)
	}
}
