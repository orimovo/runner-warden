package scheduler

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/admission"
)

// hostOpts sends every job to one remote host with a memory budget: this
// host fits nothing.
func hostOpts(mem int64, slots int) func(*Options) {
	return func(o *Options) {
		o.Budget = 1
		o.LinuxHosts = []RemoteHost{{Name: "pc", Slots: slots, Mem: mem}}
		o.Costs = []admission.Rule{
			{Match: "a/r/ci.yml/heavy*", Mem: 7 * gib},
			{Match: "a/r/ci.yml/mid*", Mem: 3 * gib},
			{Match: "a/r/ci.yml/huge", Mem: 20 * gib},
		}
	}
}

func onHost(t *testing.T, h *harness, id, host string) {
	t.Helper()
	g, ok := h.startsFor(id)
	if !ok || g.Host != host {
		t.Fatalf("job %s: want a runner on %q, got %+v %v", id, host, g, ok)
	}
}

func waits(t *testing.T, h *harness, id string) {
	t.Helper()
	if g, ok := h.startsFor(id); ok {
		t.Fatalf("job %s should wait, got a runner on %q", id, g.Host)
	}
}

func hostUse(h *harness, name string) HostUsage {
	for _, u := range h.s.Snapshot().Hosts {
		if u.Name == name {
			return u
		}
	}
	return HostUsage{}
}

func TestHostFillsItsMemoryBudget(t *testing.T) {
	h := newHarness(t, hostOpts(16*gib, 0))
	a := h.assign(lane("a", 1), h.job("a", "heavy-1"))
	b := h.assign(lane("a", 2), h.job("a", "heavy-2"))
	onHost(t, h, a.JobID, "pc")
	onHost(t, h, b.JobID, "pc")
	c := h.assign(lane("a", 3), h.job("a", "heavy-3"))
	waits(t, h, c.JobID) // 7+7+7 > 16
	d := h.assign(lane("a", 4), h.job("a", "light"))
	onHost(t, h, d.JobID, "pc") // 7+7+1 fits: no job count cap
	if u := hostUse(h, "pc"); u.Runners != 3 || u.Reserved != 15*gib || u.Budget != 16*gib {
		t.Fatalf("host usage: %+v", u)
	}
	ra := h.begin(lane("a", 1), a)
	h.done(lane("a", 1), a, ra, "succeeded")
	h.tick(time.Second)
	onHost(t, h, c.JobID, "pc") // the freed 7 GiB takes the waiting heavy job
}

func TestHostSlotsStillCapWithBudget(t *testing.T) {
	h := newHarness(t, hostOpts(64*gib, 2))
	a := h.assign(lane("a", 1), h.job("a", "light"))
	b := h.assign(lane("a", 2), h.job("a", "light"))
	c := h.assign(lane("a", 3), h.job("a", "light"))
	onHost(t, h, a.JobID, "pc")
	onHost(t, h, b.JobID, "pc")
	waits(t, h, c.JobID)
}

func TestJobBiggerThanHostRunsAlone(t *testing.T) {
	h := newHarness(t, hostOpts(16*gib, 0))
	a := h.assign(lane("a", 1), h.job("a", "light"))
	onHost(t, h, a.JobID, "pc")
	big := h.assign(lane("a", 2), h.job("a", "huge"))
	waits(t, h, big.JobID)
	ra := h.begin(lane("a", 1), a)
	h.done(lane("a", 1), a, ra, "succeeded")
	h.tick(time.Second)
	onHost(t, h, big.JobID, "pc")
	next := h.assign(lane("a", 3), h.job("a", "light"))
	waits(t, h, next.JobID) // nothing joins it
}

func TestHeavyJobIsNotStarvedOffHost(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		hostOpts(8*gib, 0)(o)
		o.ReserveAfter = time.Minute
	})
	m := h.assign(lane("a", 1), h.job("a", "mid-1"))
	onHost(t, h, m.JobID, "pc") // 3 of 8
	heavy := h.assign(lane("a", 2), h.job("a", "heavy"))
	waits(t, h, heavy.JobID) // 3+7 > 8
	h.tick(2 * time.Minute)  // heavy is past ReserveAfter
	m2 := h.assign(lane("a", 3), h.job("a", "mid-2"))
	waits(t, h, m2.JobID) // would keep heavy off the host
	l := h.assign(lane("a", 4), h.job("a", "light"))
	onHost(t, h, l.JobID, "pc") // light jobs may still slip in
	rm := h.begin(lane("a", 1), m)
	h.done(lane("a", 1), m, rm, "succeeded")
	h.tick(time.Second)
	onHost(t, h, heavy.JobID, "pc") // 1+7 fits
	waits(t, h, m2.JobID)
}

func TestHostChargeFollowsTheJobTheRunnerTook(t *testing.T) {
	h := newHarness(t, hostOpts(16*gib, 0))
	a := h.assign(lane("a", 1), h.job("a", "light"))
	onHost(t, h, a.JobID, "pc")
	// GitHub hands the runner a heavier job of the same lane instead.
	g, _ := h.startsFor(a.JobID)
	other := h.job("a", "heavy-x")
	other.RunnerName = "rn-" + g.Key
	h.s.Assigned(lane("a", 1).ScaleSetKey, 1, other)
	h.s.Started(lane("a", 1).ScaleSetKey, 1, other)
	h.wait()
	// The runner now holds 7 GiB; the light job got a new runner (1 GiB).
	if u := hostUse(h, "pc"); u.Runners != 2 || u.Reserved != 8*gib {
		t.Fatalf("host usage %+v, want 2 runners holding 8 GiB", u)
	}
}

func jobInSnapshot(h *harness, id string) (JobStatus, bool) {
	for _, l := range h.s.Snapshot().Lanes {
		for _, j := range l.Jobs {
			if j.JobID == id {
				return j, true
			}
		}
	}
	return JobStatus{}, false
}

func TestSnapshotJobNamesItsHost(t *testing.T) {
	h := newHarness(t, hostOpts(16*gib, 0))
	a := h.assign(lane("a", 1), h.job("a", "light"))
	onHost(t, h, a.JobID, "pc")
	if j, ok := jobInSnapshot(h, a.JobID); !ok || j.Host != "pc" {
		t.Fatalf("job on a linked host: %+v %v", j, ok)
	}
}

func TestSnapshotLocalJobHasNoHost(t *testing.T) {
	h := newHarness(t, nil)
	a := h.assign(lane("a", 1), h.job("a", "light"))
	if j, ok := jobInSnapshot(h, a.JobID); !ok || j.Host != "" {
		t.Fatalf("job on this host: %+v %v", j, ok)
	}
}
