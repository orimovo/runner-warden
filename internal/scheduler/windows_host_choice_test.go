package scheduler

import (
	"testing"

	"github.com/orimovo/runner-warden/internal/core"
)

// twoWinHosts offers "pc" and "cloud", with 4 slots each; down hosts take
// nothing. The pool's own answer is always "pc", as it claims later.
func twoWinHosts(down map[string]bool) func(*Options) {
	return func(o *Options) {
		winHostOpts(o)
		o.WindowsHosts = []RemoteHost{
			{Name: "pc", OS: core.Windows, Slots: 4},
			{Name: "cloud", OS: core.Windows, Slots: 4},
		}
		o.VMNamed = func(name string) (int64, bool, bool, bool) { return 0, !down[name], true, !down[name] }
	}
}

func TestWindowsJobsSpreadOverHosts(t *testing.T) {
	h := newHarness(t, twoWinHosts(nil))
	for i := 1; i <= 4; i++ {
		h.assign(pcWinLane(i), h.job("a", "win"))
	}
	if pc, cloud := hostUse(h, "pc").Runners, hostUse(h, "cloud").Runners; pc != 2 || cloud != 2 {
		t.Fatalf("pc %d, cloud %d, want 2 each", pc, cloud)
	}
}

func TestWindowsJobsSkipDownHost(t *testing.T) {
	h := newHarness(t, twoWinHosts(map[string]bool{"pc": true}))
	for i := 1; i <= 2; i++ {
		h.assign(pcWinLane(i), h.job("a", "win"))
	}
	if pc, cloud := hostUse(h, "pc").Runners, hostUse(h, "cloud").Runners; pc != 0 || cloud != 2 {
		t.Fatalf("pc %d, cloud %d, want all on cloud", pc, cloud)
	}
}

func TestWindowsJobsSkipHostNotServingTarget(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		twoWinHosts(nil)(o)
		o.WindowsHosts[1].Serves = func(core.Target) bool { return false }
	})
	for i := 1; i <= 2; i++ {
		h.assign(pcWinLane(i), h.job("a", "win"))
	}
	if n := hostUse(h, "cloud").Runners; n != 0 {
		t.Fatalf("cloud runs %d jobs it does not serve", n)
	}
}

// A full shared machine does not hold a job another host can take.
func TestFullSharedMachineLeavesJobToOtherHost(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		twoWinHosts(nil)(o)
		o.WindowsHosts[1].Slots = 1 // "pc" has more room of its own
		o.Shared = []SharedMachine{{Name: "pc", Slots: 1, Members: []SharedMember{
			{Name: "pc", OS: core.Windows}, {Name: "wsl", OS: core.Linux},
		}}}
	})
	h.assign(lane("a", 1), h.job("a", "lin"))
	if hostUse(h, "wsl").Runners != 1 {
		t.Fatal("setup: the Linux job should hold the shared slot")
	}
	h.assign(pcWinLane(1), h.job("a", "win"))
	if pc, cloud := hostUse(h, "pc").Runners, hostUse(h, "cloud").Runners; pc != 0 || cloud != 1 {
		t.Fatalf("pc %d, cloud %d, want the job on cloud", pc, cloud)
	}
}
