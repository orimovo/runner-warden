package scheduler

import "github.com/orimovo/runner-warden/internal/core"

// sharedOf finds the shared machine host name is on, and its index there.
func (s *Scheduler) sharedOf(name string) (*SharedMachine, int) {
	for i := range s.o.Shared {
		for j, m := range s.o.Shared[i].Members {
			if m.Name == name {
				return &s.o.Shared[i], j
			}
		}
	}
	return nil, -1
}

// memberLoad counts the runners on member m: Linux runners by their host,
// Windows runners by the machine they were started for.
func (s *Scheduler) memberLoad(m SharedMember) int {
	n := 0
	for _, rr := range s.runners {
		if m.OS == core.Windows {
			if rr.lane.OS == core.Windows && rr.machine == m.Name {
				n++
			}
		} else if rr.host == m.Name {
			n++
		}
	}
	return n
}

// memberServes reports that member m could run rec: its OS and target, not
// pinned elsewhere or to this host.
func (s *Scheduler) memberServes(m SharedMember, rec *jobRec) bool {
	os := m.OS
	if os == "" {
		os = core.Linux
	}
	if rec.lane.OS != os || (m.Serves != nil && !m.Serves(rec.lane.Target)) {
		return false
	}
	if rec.machine != "" {
		return rec.machine == m.Name
	}
	return !rec.local
}

// fitsHere reports that a Linux job would take this host now rather than go
// to a remote host. It ignores the oldest-waiter block: a job counted as
// fitting here only lowers its OS's claim on a shared machine.
func (s *Scheduler) fitsHere(rec *jobRec) bool {
	if s.vmManaged(rec.lane) || s.o.HostsOnly[rec.lane.OS] || rec.machine != "" {
		return false
	}
	local, _ := s.canStartRunner(rec.lane.Target)
	return local && s.led.CanFit(s.fullReq(rec))
}

// memberWaiting counts the held jobs member m could take: every held job of
// its OS and targets, except Linux jobs this host has room for now.
func (s *Scheduler) memberWaiting(m SharedMember) int {
	n := 0
	for _, r := range s.jobs {
		if r.phase == pHeld && r.unboundAt.IsZero() && r.inQueue && s.memberServes(m, r) && !s.fitsHere(r) {
			n++
		}
	}
	return n
}

// memberReady reports that member m can start a waiting job now, share
// aside: some lane head it serves passes every other check of tryGrant.
func (s *Scheduler) memberReady(m SharedMember) bool {
	now := s.now()
	for _, r := range s.heads() {
		if now.Before(r.notBefore) || !s.memberServes(m, r) || s.ruleFull(r) {
			continue
		}
		if _, ok := s.canStartRunner(r.lane.Target); !ok {
			continue
		}
		if m.OS == core.Windows {
			if r.machine == "" {
				if vm, ok := s.remoteVM(r.lane); ok && vm == m.Name {
					return true
				}
				continue
			}
			if s.o.VMNamed != nil {
				if _, _, remote, idle := s.o.VMNamed(m.Name); remote && idle {
					return true
				}
			}
			continue
		}
		if s.fitsHere(r) {
			continue
		}
		for _, h := range s.linuxHosts() {
			if h.Name == m.Name && s.hostFree(h, r) && !s.hostHeld(h, r) {
				return true
			}
		}
	}
	return false
}

// before reports that member a wins a tie for the next slot over member b:
// Windows first, then the earlier member.
func before(sm *SharedMachine, a, b int) bool {
	wa, wb := sm.Members[a].OS == core.Windows, sm.Members[b].OS == core.Windows
	if wa != wb {
		return wa
	}
	return a < b
}

// shareOK reports whether a job may take a slot of the shared machine host
// name is on (true when it is on none). The machine must have a free slot,
// and that slot must not be the last one owed to another host with waiting
// jobs and no runner there. A host with no runner there takes it (it is owed
// one); otherwise no other host that could start a job now may have more
// jobs waiting (or as many and win the tie).
func (s *Scheduler) shareOK(name string) bool {
	sm, me := s.sharedOf(name)
	if sm == nil {
		return true
	}
	load := make([]int, len(sm.Members))
	wait := make([]int, len(sm.Members))
	total := 0
	for i, m := range sm.Members {
		load[i], wait[i] = s.memberLoad(m), s.memberWaiting(m)
		total += load[i]
	}
	if wait[me] == 0 { // the job asking is not counted (it fits here, say)
		wait[me] = 1
	}
	free := sm.Slots - total
	owed := 0
	for i := range sm.Members {
		if i != me && wait[i] > 0 && load[i] == 0 {
			owed++
		}
	}
	if free-1 < owed {
		return false
	}
	if load[me] == 0 { // the slot it is owed
		return true
	}
	for i, m := range sm.Members {
		if i == me || wait[i] < wait[me] || (wait[i] == wait[me] && !before(sm, i, me)) {
			continue
		}
		if s.memberReady(m) {
			return false
		}
	}
	return true
}

// sharedUsage reports each shared machine's hosts: runners and waiting jobs.
func (s *Scheduler) sharedUsage() []SharedUsage {
	var out []SharedUsage
	for _, sm := range s.o.Shared {
		u := SharedUsage{Name: sm.Name, Slots: sm.Slots}
		for _, m := range sm.Members {
			u.Members = append(u.Members, SharedHostUsage{Name: m.Name, OS: m.OS, Runners: s.memberLoad(m), Waiting: s.memberWaiting(m)})
		}
		out = append(out, u)
	}
	return out
}
