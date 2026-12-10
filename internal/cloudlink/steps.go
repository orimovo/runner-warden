package cloudlink

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"
)

const (
	stepsTTL     = 8 * time.Second // a running job's steps are fetched at most this often
	stepsMaxJobs = 12              // GitHub calls per report, at most
)

// StepsFunc fetches a GitHub job's steps.
type StepsFunc func(ctx context.Context, owner, repo string, jobID int64) ([]JobStep, error)

// stepCache keeps each running job's steps for stepsTTL, so a watched host
// costs GitHub one call per running job every few seconds, and none when
// nobody is looking.
type stepCache struct {
	mu   sync.Mutex
	jobs map[string]stepEntry
}

type stepEntry struct {
	at    time.Time
	steps []JobStep
}

// runningJob is the part of a status job the steps need.
type runningJob struct {
	JobID string `json:"job_id"`
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	State string `json:"state"`
}

// jobsWithSteps lists the jobs in a status report that run on a runner: the
// ones GitHub has steps for.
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
			if j.State != "running" && j.State != "started" {
				continue
			}
			if _, err := strconv.ParseInt(j.JobID, 10, 64); err != nil || j.Owner == "" || j.Repo == "" {
				continue
			}
			out = append(out, j)
		}
	}
	return out
}

// steps returns each running job's steps, from the cache or GitHub. A job
// GitHub can't answer for is left out: the dashboard shows it without steps.
func (c *stepCache) steps(ctx context.Context, fetch StepsFunc, jobs []runningJob, now time.Time) map[string][]JobStep {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs == nil {
		c.jobs = map[string]stepEntry{}
	}
	out := map[string][]JobStep{}
	live := map[string]bool{}
	calls := 0
	for _, j := range jobs {
		live[j.JobID] = true
		e, ok := c.jobs[j.JobID]
		if (!ok || now.Sub(e.at) >= stepsTTL) && calls < stepsMaxJobs {
			calls++
			id, _ := strconv.ParseInt(j.JobID, 10, 64)
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			got, err := fetch(fctx, j.Owner, j.Repo, id)
			cancel()
			if err == nil {
				e, ok = stepEntry{at: now, steps: got}, true
				c.jobs[j.JobID] = e
			}
		}
		if ok && len(e.steps) > 0 {
			out[j.JobID] = e.steps
		}
	}
	for id := range c.jobs {
		if !live[id] {
			delete(c.jobs, id)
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
