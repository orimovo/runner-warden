package scheduler

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/admission"
	"github.com/orimovo/runner-warden/internal/core"
)

// One PC that is a Windows host ("pc") and, through WSL, a Linux host
// ("wsl"), sharing 4 job slots. This host fits no Linux job, so Linux jobs
// can only go to the PC.
func sharedOpts(o *Options) {
	o.Budget = 1
	o.LinuxHosts = []RemoteHost{{Name: "wsl"}}
	o.VMCost = func(LaneKey) (int64, bool) { return 0, true }
	o.RemoteVM = func(LaneKey) (string, bool) { return "pc", true }
	o.VMNamed = func(name string) (int64, bool, bool, bool) { return 0, true, name == "pc", true }
	o.Shared = []SharedMachine{{Name: "pc", Slots: 4, Members: []SharedMember{
		{Name: "wsl", OS: core.Linux}, {Name: "pc", OS: core.Windows},
	}}}
}

func pcWinLane(n int) LaneKey {
	return LaneKey{core.ScaleSetKey{Target: core.Target{Owner: "a"}, OS: core.Windows}, n}
}

type queued struct {
	lane LaneKey
	job  core.Job
}

// queue assigns linux and windows jobs while draining, then lets the
// scheduler divide the PC with the whole queue in view.
func (h *harness) queue(linux, windows int) (ls, ws []queued) {
	h.s.Drain(true)
	for i := range linux {
		l := lane("a", 10+i)
		ls = append(ls, queued{l, h.assign(l, h.job("a", "lin"))})
	}
	for i := range windows {
		l := pcWinLane(10 + i)
		ws = append(ws, queued{l, h.assign(l, h.job("a", "win"))})
	}
	h.s.Drain(false)
	h.tick(time.Second)
	return ls, ws
}

func (h *harness) shared(name string) map[core.OS]SharedHostUsage {
	out := map[core.OS]SharedHostUsage{}
	for _, u := range h.s.Snapshot().Shared {
		if u.Name == name {
			for _, m := range u.Members {
				out[m.OS] = m
			}
		}
	}
	return out
}

func (h *harness) wantSplit(t *testing.T, linux, windows int) {
	t.Helper()
	u := h.shared("pc")
	if u[core.Linux].Runners != linux || u[core.Windows].Runners != windows {
		t.Fatalf("want %d linux + %d windows on the pc, got %+v", linux, windows, u)
	}
}

func TestSharedMachineDivision(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		linuxQ, windowsQ     int
		wantLinux, wantWin   int
		wantLinuxW, wantWinW int
	}{
		{"linux heavy", 6, 2, 3, 1, 3, 1},
		{"windows heavy", 2, 6, 1, 3, 1, 3},
		{"mixed, tie favours windows", 3, 3, 2, 2, 1, 1},
		{"mixed, one more linux", 4, 3, 2, 2, 2, 1},
		{"linux only", 6, 0, 4, 0, 2, 0},
		{"windows only", 0, 6, 0, 4, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, sharedOpts)
			h.queue(tc.linuxQ, tc.windowsQ)
			h.wantSplit(t, tc.wantLinux, tc.wantWin)
			u := h.shared("pc")
			if u[core.Linux].Waiting != tc.wantLinuxW || u[core.Windows].Waiting != tc.wantWinW {
				t.Fatalf("waiting: %+v", u)
			}
		})
	}
}

func TestSharedMachineNoStarvation(t *testing.T) {
	h := newHarness(t, sharedOpts)
	ls, _ := h.queue(8, 0)
	h.wantSplit(t, 4, 0)
	// One Windows job against four waiting Linux ones: it still gets the
	// next free slot, because Windows has no runner on the PC.
	w := h.assign(pcWinLane(1), h.job("a", "win"))
	waits(t, h, w.JobID) // no free slot yet
	r := h.begin(ls[0].lane, ls[0].job)
	h.done(ls[0].lane, ls[0].job, r, "succeeded")
	h.tick(time.Second)
	if g, ok := h.startsFor(w.JobID); !ok || g.Machine != "pc" {
		t.Fatalf("windows job starved: %+v %v", g, ok)
	}
	h.wantSplit(t, 3, 1)
}

func TestSharedMachineKeepsASlotForTheOtherOS(t *testing.T) {
	h := newHarness(t, sharedOpts)
	ls, _ := h.queue(1, 6)
	h.wantSplit(t, 1, 3)
	// The Linux job ends with no other Linux work: Windows may now use the
	// whole PC.
	r := h.begin(ls[0].lane, ls[0].job)
	h.done(ls[0].lane, ls[0].job, r, "succeeded")
	h.tick(time.Second)
	h.wantSplit(t, 0, 4)
}

func TestSharedMachineYieldsOnlyToAReadyHost(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		sharedOpts(o)
		// The WSL side is down: Linux waits, but Windows must not leave
		// slots idle for it.
		o.HostUp = func(string) bool { return false }
	})
	h.queue(6, 2)
	h.wantSplit(t, 0, 2)
	u := h.shared("pc")
	if u[core.Linux].Waiting != 6 {
		t.Fatalf("%+v", u)
	}
}

func TestSharedMachineLinuxFittingHereIsNotDemand(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		sharedOpts(o)
		o.Budget = 100 * gib // every Linux job fits on this host
	})
	h.queue(6, 0)
	h.wantSplit(t, 0, 0)
	if u := h.shared("pc"); u[core.Linux].Waiting != 0 {
		t.Fatalf("%+v", u)
	}
}

func TestUnsharedHostsUnaffected(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		sharedOpts(o)
		o.Shared = nil
		o.LinuxHosts = []RemoteHost{{Name: "wsl", Slots: 4}}
	})
	h.queue(6, 6)
	var lin, win int
	h.run.mu.Lock()
	for _, g := range h.run.starts {
		if g.Host == "wsl" {
			lin++
		} else if g.Machine == "pc" {
			win++
		}
	}
	h.run.mu.Unlock()
	if lin != 4 || win != 6 {
		t.Fatalf("without a shared machine each host keeps its own cap: %d linux, %d windows", lin, win)
	}
}

func TestShareHeldWindowsJobDoesNotBlockThisHost(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		sharedOpts(o)
		o.Budget = 10 * gib
		o.DefaultJobMem = 2 * gib // heavier than light_threshold
		o.HostUp = func(string) bool { return true }
		o.Costs = []admission.Rule{{Match: "a/r/ci.yml/lin", Machine: "wsl"}}
	})
	// Fill the PC with Linux jobs pinned to WSL, then queue a Windows job
	// that has to wait for its share.
	ls, _ := h.queue(4, 0)
	for _, q := range ls {
		h.begin(q.lane, q.job) // running, so never reaped as jobless
	}
	h.wantSplit(t, 4, 0)
	w := h.assign(pcWinLane(1), h.job("a", "win"))
	h.tick(10 * time.Minute) // past reserve_after and hold_max
	waits(t, h, w.JobID)
	if h.nStarts() != 4 {
		t.Fatalf("held windows job was parked or started: %d starts", h.nStarts())
	}
	// A local Linux job is not blocked by it.
	j := h.assign(lane("a", 1), h.job("a", "local"))
	onHost(t, h, j.JobID, "")
}
