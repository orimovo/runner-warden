package daemon

import (
	"context"
	"errors"
	"strconv"

	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// cloudHost lets the Cloud agent use the control API's handlers, and
// nothing more.
type cloudHost struct {
	h        hookapi.Handlers
	instance string
}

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

// GitHubLogin keeps both the OAuth exchange and the token on this host.
// The same handler as the CLI validates the account, saves it and wakes sync.
func (c cloudHost) GitHubLogin(ctx context.Context, prompt func(string, int) error) (string, error) {
	src, err := configsync.LoadSource(c.instance)
	if err != nil {
		return "", errors.New("cannot read config-source.toml on this host")
	}
	if src != nil && src.TokenFile != "" {
		return "", errors.New("config sync uses an explicit token_file in config-source.toml. Update that token on the host")
	}
	token, err := ghlink.DeviceLogin(ctx, prompt)
	if err != nil {
		return "", err
	}
	r := c.h.GitHubLink(ctx, hookapi.GitHubLinkRequest{Token: token.Token, Renewal: token.Renewal, Via: ghlink.ViaDevice})
	if r.Error != "" {
		return "", errors.New("could not verify or save the GitHub sign-in on this host")
	}
	return r.Link.Login, nil
}

func (c cloudHost) Update(ctx context.Context, version string) (any, error) {
	r := c.h.Update(ctx, hookapi.UpdateRequest{Version: version})
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	return r, nil
}

func (d *Daemon) configTools() (string, *cloudlink.ConfigEditor) {
	src, err := configsync.LoadSource(d.cfg.Instance)
	if err != nil {
		return "unavailable", nil
	}
	login := "device"
	if src != nil && src.TokenFile != "" {
		login = "token_file"
	} else if !ghlink.HasOwnSignIn() {
		login = "unavailable"
	}
	if d.sync == nil || src == nil {
		return login, nil
	}
	return login, configEditor(*src, d.sync.Status(), d.cfg)
}

func configEditor(src configsync.Source, st configsync.Status, cfg *config.Config) *cloudlink.ConfigEditor {
	limits := cfg.Limits
	if st.Commit == "" || st.Pending != "" || (st.Result != configsync.ResultInSync && st.Result != configsync.ResultApplied) ||
		src.Repo != st.Repo || src.Path != st.Path || src.Ref != st.Ref {
		return nil
	}
	size := func(v config.Size) string {
		if v%(1<<30) == 0 {
			return strconv.FormatInt(int64(v)>>30, 10) + "GiB"
		}
		if v%(1<<20) == 0 {
			return strconv.FormatInt(int64(v)>>20, 10) + "MiB"
		}
		return strconv.FormatInt(int64(v), 10) + "B"
	}
	return &cloudlink.ConfigEditor{Source: src.String(), Commit: st.Commit, Values: map[string]string{
		"cloud_actions": cfg.CloudActions(), "terminal": strconv.FormatBool(cfg.Cloud.Terminal), "job_logs": strconv.FormatBool(cfg.Cloud.JobLogs),
		"memory_budget": size(limits.MemoryBudget), "default_job_mem": size(limits.DefaultJobMem),
		"lanes": strconv.Itoa(limits.Lanes), "max_runners": strconv.Itoa(limits.MaxRunners), "max_parked": strconv.Itoa(limits.MaxParked),
	}}
}

// newCloud builds the Cloud agent over the control handlers. It idles
// until the instance is linked.
func (d *Daemon) newCloud() *cloudlink.Agent {
	a := cloudlink.New(d.cfg.Instance, Version, cloudHost{h: d.controlHandlers(), instance: d.cfg.Instance}, d.cfg.CloudActions, d.log.With("component", "cloud"))
	a.ConfigTools = d.configTools
	if d.sync != nil {
		a.Propose = d.sync.Propose
	}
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
