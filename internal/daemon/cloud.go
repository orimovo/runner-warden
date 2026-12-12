package daemon

import (
	"context"
	"errors"

	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// cloudHost lets the Cloud agent use the control API's handlers, and
// nothing more.
type cloudHost struct{ h hookapi.Handlers }

func (c cloudHost) Status(ctx context.Context) (any, error) { return c.h.Status(ctx) }

func (c cloudHost) CleanupPlan(ctx context.Context) ([]core.CleanupHost, error) {
	r := c.h.Cleanup(ctx, hookapi.CleanupRequest{DryRun: true})
	if r.Error != "" {
		return nil, errors.New(r.Error)
	}
	return r.Hosts, nil
}

func (c cloudHost) Cleanup(ctx context.Context, items, del []string) ([]core.CleanupHost, error) {
	r := c.h.Cleanup(ctx, hookapi.CleanupRequest{Items: items, Delete: del, WaitSeconds: 300})
	if r.Error != "" {
		return r.Hosts, errors.New(r.Error)
	}
	return r.Hosts, nil
}

func (c cloudHost) MacCleanup(ctx context.Context, host string) (any, error) {
	r := c.h.MacCleanup(ctx, hookapi.MacCleanupRequest{Host: host, WaitSeconds: 300})
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	return r, nil
}

func (c cloudHost) Drain(on bool) error { return c.h.Drain(on) }

func (c cloudHost) KillRunner(ctx context.Context, name string) error { return c.h.Kill(ctx, name) }

func (c cloudHost) ConfigSync(ctx context.Context) (any, error) {
	st := c.h.ConfigSync(ctx, configsync.SyncRequest{})
	return st, nil
}

func (c cloudHost) Update(ctx context.Context, version string) (any, error) {
	r := c.h.Update(ctx, hookapi.UpdateRequest{Version: version})
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	return r, nil
}

// newCloud builds the Cloud agent over the control handlers. It idles
// until the instance is linked.
func (d *Daemon) newCloud() *cloudlink.Agent {
	a := cloudlink.New(d.cfg.Instance, Version, cloudHost{d.controlHandlers()}, d.cfg.CloudActions, d.log.With("component", "cloud"))
	a.UpdateStatus = dailyUpdates.status
	a.SetAutoUpdate = dailyUpdates.set
	a.JobLogs = d.cfg.CloudJobLogs
	a.Terminal = d.cfg.Cloud.Terminal
	a.Console = d.jobConsole
	if s, ok := d.rest.(runJobLister); ok {
		a.Steps = func(ctx context.Context, owner, repo string, runID int64) ([]cloudlink.RunJob, error) {
			got, err := s.RunJobs(ctx, owner, repo, runID)
			if err != nil {
				return nil, err
			}
			out := make([]cloudlink.RunJob, len(got))
			for i, j := range got {
				rj := cloudlink.RunJob{ID: j.ID, Name: j.Name, Runner: j.Runner}
				for _, st := range j.Steps {
					rj.Steps = append(rj.Steps, cloudlink.JobStep{Number: st.Number, Name: st.Name, Status: st.Status,
						Conclusion: st.Conclusion, StartedAt: st.StartedAt, CompletedAt: st.CompletedAt})
				}
				out[i] = rj
			}
			return out, nil
		}
	}
	return a
}

// jobConsole reads the console output of the job runner is running, from
// whichever backend the runner is on.
func (d *Daemon) jobConsole(ctx context.Context, runner string) ([]console.Section, error) {
	d.mu.Lock()
	rr := d.runners[runner]
	var b core.Backend
	var h core.Handle
	if rr != nil {
		b, h = d.backends[rr.lane.OS], rr.handle
	}
	d.mu.Unlock()
	if b == nil {
		return nil, errors.New("no such runner: " + runner)
	}
	r, ok := b.(core.ConsoleReader)
	if !ok {
		return nil, errors.New("this backend cannot read job output")
	}
	files, err := r.Console(ctx, h)
	if err != nil {
		return nil, err
	}
	return console.Sections(files), nil
}

// runJobLister lists a run's jobs and their steps from GitHub, for the
// Cloud dashboard.
type runJobLister interface {
	RunJobs(ctx context.Context, owner, repo string, runID int64) ([]gh.RunJob, error)
}

// cloudLink links, unlinks or describes the Cloud link for the CLI (the
// link file is root's, so the service writes it).
func (d *Daemon) cloudLink(ctx context.Context, req hookapi.CloudLinkRequest) hookapi.CloudLinkResponse {
	if d.cloud == nil {
		return hookapi.CloudLinkResponse{Error: "Cloud is not available in this service"}
	}
	switch {
	case req.Off:
		if err := d.cloud.Unlink(ctx); err != nil {
			return hookapi.CloudLinkResponse{Error: err.Error()}
		}
		return hookapi.CloudLinkResponse{}
	case req.Code != "":
		if _, err := d.cloud.Link(ctx, req.Server, req.Code, req.Name); err != nil {
			return hookapi.CloudLinkResponse{Error: err.Error()}
		}
	}
	return hookapi.CloudLinkResponse{Link: d.cloud.Info()}
}
