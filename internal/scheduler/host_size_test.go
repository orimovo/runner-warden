package scheduler

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

func reports(mem int64, cpus int) func() (int64, int) {
	return func() (int64, int) { return mem, cpus }
}

func TestRemoteHostSized(t *testing.T) {
	for name, c := range map[string]struct {
		in        RemoteHost
		slots     int
		mem       int64
		problemed bool
	}{
		"no size func keeps config":    {in: RemoteHost{Slots: 3}, slots: 3},
		"unknown size: old default":    {in: RemoteHost{Size: reports(0, 0)}, slots: autoSlotsUnknown},
		"auto: cpus and 15% reserve":   {in: RemoteHost{Size: reports(20*gib, 6)}, slots: 6, mem: 17 * gib},
		"auto: at least 2 GiB reserve": {in: RemoteHost{Size: reports(8*gib, 4)}, slots: 4, mem: 6 * gib},
		"keep_free sets the reserve":   {in: RemoteHost{KeepFree: 6 * gib, Size: reports(16*gib, 8)}, slots: 8, mem: 10 * gib},
		"keep_free keeps a slot cap":   {in: RemoteHost{KeepFree: 6 * gib, Slots: 2, Size: reports(16*gib, 8)}, slots: 2, mem: 10 * gib},
		"keep_free too large":          {in: RemoteHost{KeepFree: 32 * gib, Size: reports(20*gib, 2)}, slots: 2, mem: 17 * gib, problemed: true},
		"budget within memory kept":    {in: RemoteHost{Mem: 9 * gib, Size: reports(20*gib, 6)}, mem: 9 * gib},
		"budget over memory cut":       {in: RemoteHost{Mem: 64 * gib, Size: reports(20*gib, 6)}, mem: 17 * gib, problemed: true},
		"slots only: memory unchecked": {in: RemoteHost{Slots: 4, Size: reports(20*gib, 6)}, slots: 4},
	} {
		got, problem := c.in.sized()
		if got.Slots != c.slots || got.Mem != c.mem || (problem != "") != c.problemed {
			t.Errorf("%s: slots %d mem %d problem %q", name, got.Slots, got.Mem, problem)
		}
	}
}

// A host with no limits in its config fills by the memory its agent reports
// once it has reported, and takes at most the old two jobs before that.
func TestHostSizesItselfFromItsReport(t *testing.T) {
	mem, cpus := int64(0), 0
	h := newHarness(t, func(o *Options) {
		hostOpts(0, 0)(o)
		o.LinuxHosts[0].Size = func() (int64, int) { return mem, cpus }
	})
	a := h.assign(lane("a", 1), h.job("a", "mid-1"))
	b := h.assign(lane("a", 2), h.job("a", "mid-2"))
	c := h.assign(lane("a", 3), h.job("a", "mid-3"))
	onHost(t, h, a.JobID, "pc")
	onHost(t, h, b.JobID, "pc")
	waits(t, h, c.JobID) // not sized yet: two slots
	mem, cpus = 20*gib, 8
	h.tick(time.Second)
	onHost(t, h, c.JobID, "pc") // 3 GiB jobs, 17 GiB budget
	if u := hostUse(h, "pc"); u.Slots != 8 || u.Budget != 17*gib {
		t.Fatalf("host usage: %+v", u)
	}
}

// A job held only by its target's max says so in status.
func TestHeldJobNamesTargetMax(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		hostOpts(32*gib, 0)(o)
		o.Targets = map[core.Target]TargetOpts{{Owner: "a"}: {Max: 1}}
	})
	a := h.assign(lane("a", 1), h.job("a", "mid-1"))
	b := h.assign(lane("a", 2), h.job("a", "mid-2"))
	onHost(t, h, a.JobID, "pc")
	waits(t, h, b.JobID)
	for _, l := range h.s.Snapshot().Lanes {
		for _, j := range l.Jobs {
			want := HeldReason("")
			if j.JobID == b.JobID {
				want = HeldTargetMax
			}
			if j.Held != want {
				t.Fatalf("job %s held %q, want %q", j.JobID, j.Held, want)
			}
		}
	}
}
