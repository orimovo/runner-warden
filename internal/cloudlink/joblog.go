package cloudlink

import (
	"context"
	"encoding/json"
	"time"

	"github.com/orimovo/runner-warden/internal/console"
)

// While someone has a job open, the agent reports this often so its output
// reads as live.
const (
	logInterval = 3 * time.Second
	logTimeout  = 20 * time.Second
)

// ConsoleFunc reads the console output of the job a runner is running.
type ConsoleFunc func(ctx context.Context, runner string) ([]console.Section, error)

// errJobGone is the asked job not running on this host (any more).
const errJobGone = "the job is not running on this host"

// jobLogsOn says whether the host sends job output (cloud.job_logs).
func (a *Agent) jobLogsOn() bool {
	return a.JobLogs != nil && a.JobLogs() && a.Console != nil
}

// jobLog reads the output of job, which the service asked for. It never
// fails the report: a problem is said in the log's Error.
func (a *Agent) jobLog(ctx context.Context, raw json.RawMessage, job string) *JobLog {
	out := &JobLog{JobID: job, At: a.now().UTC()}
	if !a.jobLogsOn() {
		out.Off = true
		return out
	}
	runner := runnerOf(raw, job)
	if runner == "" {
		out.Error = errJobGone
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	secs, err := a.Console(ctx, runner)
	if err != nil {
		a.Log.Debug("cloud: job output failed", "runner", runner, "error", err.Error())
		out.Error = "could not read the job's output: " + err.Error()
		return out
	}
	out.Sections = secs
	return out
}

// runnerOf finds the runner running job in a status report.
func runnerOf(raw json.RawMessage, job string) string {
	var st struct {
		Scheduler struct {
			Lanes []struct {
				Jobs []runningJob `json:"jobs"`
			} `json:"lanes"`
		} `json:"scheduler"`
	}
	if job == "" || json.Unmarshal(raw, &st) != nil {
		return ""
	}
	for _, l := range st.Scheduler.Lanes {
		for _, j := range l.Jobs {
			if j.JobID == job {
				return j.Runner
			}
		}
	}
	return ""
}
