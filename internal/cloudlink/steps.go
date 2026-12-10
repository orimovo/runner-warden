package cloudlink

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stepsTTL     = 8 * time.Second // a run's jobs are fetched at most this often
	stepsMaxRuns = 12              // GitHub calls per report, at most
)

// RunJob is one job of a workflow run as GitHub lists it, with its steps.
type RunJob struct {
	ID     int64
	Name   string
	Runner string
	Steps  []JobStep
}

// StepsFunc lists a workflow run's jobs with their steps. One call covers
// every job of the run, so a busy run costs no more than a single job.
type StepsFunc func(ctx context.Context, owner, repo string, runID int64) ([]RunJob, error)

// stepCache keeps each run's jobs for stepsTTL, so a watched host costs
// GitHub one call per active run every few seconds, and none when nobody is
// looking.
type stepCache struct {
	mu   sync.Mutex
	runs map[string]stepEntry
}

type stepEntry struct {
	at   time.Time
	jobs []RunJob
}

// runningJob is the part of a status job the steps need. JobID is
// runner-warden's own id (a UUID from the scale set), not GitHub's, so a
// job is found in its run by runner name, then by name.
type runningJob struct {
	JobID  string `json:"job_id"`
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Name   string `json:"name"`
	Runner string `json:"runner"`
	RunID  int64  `json:"run_id"`
	State  string `json:"state"`
}

func (j runningJob) ownerRepo() (string, string) {
	if o, r, ok := strings.Cut(j.Repo, "/"); ok {
		return o, r
	}
	return j.Owner, j.Repo
}

// jobsWithSteps lists the jobs in a status report that have a runner: the
// ones GitHub may have steps for.
func jobsWithSteps(raw json.RawMessage) []runningJob {
	var st struct {
		Scheduler struct {
			Lanes []struct {
				Jobs []runningJob `json:"jobs"`
			} `json:"lanes"`
		} `json:"scheduler"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return nil
	}
	var out []runningJob
	for _, l := range st.Scheduler.Lanes {
		for _, j := range l.Jobs {
			switch j.State {
			case "starting", "started", "parked", "running":
			default:
				continue
			}
			if o, r := j.ownerRepo(); j.RunID == 0 || o == "" || r == "" || j.JobID == "" {
				continue
			}
			out = append(out, j)
		}
	}
	return out
}

// match finds a status job among its run's jobs: by the runner that took
// it, then by a name only one job has, then by GitHub's numeric id.
func match(j runningJob, jobs []RunJob) *RunJob {
	if j.Runner != "" {
		for i := range jobs {
			if jobs[i].Runner == j.Runner {
				return &jobs[i]
			}
		}
	}
	var named *RunJob
	for i := range jobs {
		if jobs[i].Name == j.Name {
			if named != nil {
				named = nil // a matrix: the name alone can't tell them apart
				break
			}
			named = &jobs[i]
		}
	}
	if named != nil {
		return named
	}
	if id, err := strconv.ParseInt(j.JobID, 10, 64); err == nil {
		for i := range jobs {
			if jobs[i].ID == id {
				return &jobs[i]
			}
		}
	}
	return nil
}

// steps returns each running job's steps, keyed by runner-warden's job id,
// from the cache or GitHub. A job GitHub can't answer for is left out: the
// dashboard shows it without steps.
func (c *stepCache) steps(ctx context.Context, fetch StepsFunc, jobs []runningJob, now time.Time) map[string][]JobStep {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs == nil {
		c.runs = map[string]stepEntry{}
	}
	out := map[string][]JobStep{}
	live := map[string]bool{}
	calls := 0
	for _, j := range jobs {
		owner, repo := j.ownerRepo()
		key := owner + "/" + repo + "#" + strconv.FormatInt(j.RunID, 10)
		live[key] = true
		e, ok := c.runs[key]
		if (!ok || now.Sub(e.at) >= stepsTTL) && calls < stepsMaxRuns {
			calls++
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			got, err := fetch(fctx, owner, repo, j.RunID)
			cancel()
			if err == nil {
				e, ok = stepEntry{at: now, jobs: got}, true
				c.runs[key] = e
			}
		}
		if !ok {
			continue
		}
		if m := match(j, e.jobs); m != nil && len(m.Steps) > 0 {
			out[j.JobID] = m.Steps
		}
	}
	for k := range c.runs {
		if !live[k] {
			delete(c.runs, k)
		}
	}
	return out
}

// withSteps adds job_steps to a status report.
func withSteps(raw json.RawMessage, steps map[string][]JobStep) json.RawMessage {
	if len(steps) == 0 {
		return raw
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return raw
	}
	m["job_steps"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}
