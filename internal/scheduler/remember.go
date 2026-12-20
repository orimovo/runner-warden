package scheduler

import (
	"cmp"
	"slices"

	"github.com/orimovo/runner-warden/internal/core"
)

// A restart loses what GitHub said about the jobs still waiting: afterwards the
// lane statistics only count them. Waiting and Remember carry their identity
// across, so a placeholder gets the right [[cost]] rule (image, memory). The
// statistics still decide whether there is a placeholder at all, so a
// remembered job that was cancelled meanwhile starts nothing.

// Waiting lists the known jobs no runner has taken yet, those without a runner
// first, oldest first.
func (s *Scheduler) Waiting() []core.LaneJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.sortedJobs()
	slices.SortStableFunc(rs, func(a, b *jobRec) int {
		started := func(r *jobRec) int {
			if r.rr != nil {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(started(a), started(b)), cmp.Compare(a.seq, b.seq))
	})
	var out []core.LaneJob
	for _, r := range rs {
		if r.phase != pBound && !r.phantom && !r.synthetic && r.unboundAt.IsZero() {
			j := r.job
			j.ScaleSet = r.lane.ScaleSetKey
			out = append(out, core.LaneJob{Lane: r.lane.Lane, Job: j})
		}
	}
	// Still unused from the restart before: a second one must not lose them.
	lanes := make([]LaneKey, 0, len(s.remembered))
	for lk := range s.remembered {
		lanes = append(lanes, lk)
	}
	slices.SortFunc(lanes, laneLess)
	for _, lk := range lanes {
		for _, j := range s.remembered[lk] {
			out = append(out, core.LaneJob{Lane: lk.Lane, Job: j})
		}
	}
	return out
}

// Remember takes the jobs an earlier process had waiting.
func (s *Scheduler) Remember(jobs []core.LaneJob) {
	s.locked(func() {
		for _, j := range jobs {
			if j.Job.JobID == "" || s.jobs[j.Job.JobID] != nil {
				continue
			}
			lk := LaneKey{j.Job.ScaleSet, j.Lane}
			s.remembered[lk] = append(s.remembered[lk], j.Job)
		}
	})
}

// forgetRemembered drops a job that GitHub has reported again.
func (s *Scheduler) forgetRemembered(id string) {
	if id == "" {
		return
	}
	for lk, js := range s.remembered {
		s.remembered[lk] = slices.DeleteFunc(js, func(j core.Job) bool { return j.JobID == id })
	}
}

// recall returns the identity for a new placeholder in lane lk: the next
// remembered job's, else only the lane's target.
func (s *Scheduler) recall(lk LaneKey, id string) core.Job {
	js := s.remembered[lk]
	if len(js) == 0 {
		return core.Job{JobID: id, Owner: lk.Target.Owner, Repo: lk.Target.Repo, Name: "(unknown)", ScaleSet: lk.ScaleSetKey}
	}
	s.remembered[lk] = js[1:]
	j := js[0]
	j.JobID = id // the real job is matched as for any placeholder
	return j
}
