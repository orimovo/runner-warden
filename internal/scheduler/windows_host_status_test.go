package scheduler

import (
	"testing"

	"github.com/orimovo/runner-warden/internal/core"
)

// winHostOpts sends every Windows job to the remote Windows host "pc"
// (max_concurrent 4) and Linux jobs to the Linux host "wsl".
func winHostOpts(o *Options) {
	o.Budget = 1
	o.LinuxHosts = []RemoteHost{{Name: "wsl"}}
	o.WindowsHosts = []RemoteHost{{Name: "pc", OS: core.Windows, Slots: 4}}
	o.VMCost = func(LaneKey) (int64, bool) { return 0, true }
	o.RemoteVM = func(LaneKey) (string, bool) { return "pc", true }
	o.VMNamed = func(name string) (int64, bool, bool, bool) { return 0, true, name == "pc", true }
}

func jobHost(t *testing.T, st Status, id string) string {
	t.Helper()
	for _, l := range st.Lanes {
		for _, j := range l.Jobs {
			if j.JobID == id {
				return j.Host
			}
		}
	}
	t.Fatalf("job %s not in status", id)
	return ""
}

func TestStatusListsWindowsHostWithItsJobs(t *testing.T) {
	h := newHarness(t, winHostOpts)
	w1 := h.assign(pcWinLane(1), h.job("a", "win-1"))
	w2 := h.assign(pcWinLane(2), h.job("a", "win-2"))
	l1 := h.assign(lane("a", 1), h.job("a", "lin"))
	for _, id := range []string{w1.JobID, w2.JobID, l1.JobID} {
		if _, ok := h.startsFor(id); !ok {
			t.Fatalf("job %s got no runner", id)
		}
	}
	st := h.s.Snapshot()
	if got := jobHost(t, st, w1.JobID); got != "pc" {
		t.Fatalf("windows job host = %q, want pc", got)
	}
	if got := jobHost(t, st, w2.JobID); got != "pc" {
		t.Fatalf("windows job host = %q, want pc", got)
	}
	if got := jobHost(t, st, l1.JobID); got != "wsl" {
		t.Fatalf("linux job host = %q, want wsl", got)
	}
	want := map[string]HostUsage{
		"wsl": {Name: "wsl", OS: core.Linux, Runners: 1},
		"pc":  {Name: "pc", OS: core.Windows, Runners: 2, Slots: 4},
	}
	if len(st.Hosts) != len(want) {
		t.Fatalf("hosts: %+v", st.Hosts)
	}
	for _, u := range st.Hosts {
		u.Reserved = 0 // a Linux host's job memory, covered elsewhere
		if u != want[u.Name] {
			t.Fatalf("host %s: got %+v, want %+v", u.Name, u, want[u.Name])
		}
	}
}

// A job on a local Windows VM stays on this host: no host named.
func TestStatusLocalWindowsVMJobHasNoHost(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		winHostOpts(o)
		o.Budget = 64 * gib
		o.RemoteVM = func(LaneKey) (string, bool) { return "vm1", false }
	})
	w := h.assign(pcWinLane(1), h.job("a", "win"))
	if _, ok := h.startsFor(w.JobID); !ok {
		t.Fatal("windows job got no runner")
	}
	st := h.s.Snapshot()
	if got := jobHost(t, st, w.JobID); got != "" {
		t.Fatalf("local VM job host = %q, want none", got)
	}
	if u := hostUse(h, "pc"); u.Runners != 0 {
		t.Fatalf("pc should run nothing: %+v", u)
	}
}
