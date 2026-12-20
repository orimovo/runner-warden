package daemon

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/scheduler"
)

type fileAPI struct {
	*fakeAPI
	body  string
	err   error
	calls int
	refs  []string
}

func (f *fileAPI) GetFile(_ context.Context, _, _, _, ref string) ([]byte, string, error) {
	f.calls++
	f.refs = append(f.refs, ref)
	return []byte(f.body), "", f.err
}

func imageDaemon(api *fileAPI, allowed ...string) *Daemon {
	cfg := &config.Config{}
	cfg.Linux.AllowedImages = allowed
	return &Daemon{cfg: cfg, log: slog.New(slog.DiscardHandler), rest: api}
}

func grantFor(job string) scheduler.Grant {
	return scheduler.Grant{Job: core.Job{Owner: "Acme", Repo: "app", Name: job,
		WorkflowRef: "acme/app/.github/workflows/ci.yml@refs/pull/7/merge"}}
}

const repoFile = "image: ghcr.io/acme/ci:1\njobs:\n  - match: ci.yml/android*\n    image: ghcr.io/acme/android:1\n  - match: ci.yml/evil\n    image: docker.io/evil/x:1\n"

func TestRunnerImageFromRepo(t *testing.T) {
	api := &fileAPI{fakeAPI: &fakeAPI{}, body: repoFile}
	d := imageDaemon(api, "ghcr.io/acme/*")
	ctx := context.Background()
	if got := d.runnerImage(ctx, grantFor("android (1/2)")); got != "ghcr.io/acme/android:1" {
		t.Fatalf("android: %q", got)
	}
	if got := d.runnerImage(ctx, grantFor("test")); got != "ghcr.io/acme/ci:1" {
		t.Fatalf("default: %q", got)
	}
	if got := d.runnerImage(ctx, grantFor("evil")); got != "" {
		t.Fatalf("image outside allowlist used: %q", got)
	}
	if api.calls != 1 || api.refs[0] != "refs/pull/7/merge" {
		t.Fatalf("want one cached read at the workflow ref, got %d %v", api.calls, api.refs)
	}
}

func TestRunnerImageRuleWinsAndAllowlistGates(t *testing.T) {
	api := &fileAPI{fakeAPI: &fakeAPI{}, body: repoFile}
	g := grantFor("test")
	g.Image = "host/rule:1"
	if got := imageDaemon(api).runnerImage(context.Background(), g); got != "host/rule:1" {
		t.Fatalf("rule: %q", got)
	}
	if got := imageDaemon(api).runnerImage(context.Background(), grantFor("test")); got != "" || api.calls != 0 {
		t.Fatalf("empty allowlist must not read the repo: %q calls=%d", got, api.calls)
	}
}

func TestRunnerImageMissingOrBrokenFile(t *testing.T) {
	ctx := context.Background()
	missing := &fileAPI{fakeAPI: &fakeAPI{}, err: gh.ErrNotFound}
	d := imageDaemon(missing, "*")
	if d.runnerImage(ctx, grantFor("a")) != "" || d.runnerImage(ctx, grantFor("b")) != "" || missing.calls != 1 {
		t.Fatalf("404 should be cached, calls=%d", missing.calls)
	}
	flaky := &fileAPI{fakeAPI: &fakeAPI{}, err: errors.New("boom")}
	d = imageDaemon(flaky, "*")
	_, _ = d.runnerImage(ctx, grantFor("a")), d.runnerImage(ctx, grantFor("a"))
	if flaky.calls != 2 {
		t.Fatalf("transient errors must not be cached, calls=%d", flaky.calls)
	}
	bad := &fileAPI{fakeAPI: &fakeAPI{}, body: "imgae: x\n"}
	if imageDaemon(bad, "*").runnerImage(ctx, grantFor("a")) != "" {
		t.Fatal("invalid file must fall back to default")
	}
}

func TestWorkflowRefOnlyForOwnRepo(t *testing.T) {
	j := core.Job{Owner: "acme", Repo: "app", WorkflowRef: "acme/shared/.github/workflows/x.yml@refs/heads/main"}
	if workflowRef(j) != "" {
		t.Fatal("reusable workflow from another repo must read the default branch")
	}
}

func TestKeepToolsFromRepo(t *testing.T) {
	ctx := context.Background()
	j := grantFor("ios").Job
	d := imageDaemon(&fileAPI{fakeAPI: &fakeAPI{}, body: "keep_tools: [\"flutter/isolink-*\"]\n"})
	if p := d.keepTools(ctx, j); p == nil || p.Repo != "acme/app" || len(p.Patterns) != 1 || p.Patterns[0] != "flutter/isolink-*" {
		t.Fatalf("%+v", p)
	}
	d = imageDaemon(&fileAPI{fakeAPI: &fakeAPI{}, err: gh.ErrNotFound})
	if p := d.keepTools(ctx, j); p == nil || len(p.Patterns) != 0 {
		t.Fatalf("no file pins nothing: %+v", p)
	}
	for name, api := range map[string]*fileAPI{
		"fetch failed": {fakeAPI: &fakeAPI{}, err: errors.New("boom")},
		"invalid":      {fakeAPI: &fakeAPI{}, body: "keep_tools: [\"$(id)\"]\n"},
	} {
		if p := imageDaemon(api).keepTools(ctx, j); p != nil {
			t.Fatalf("%s must keep the earlier pins: %+v", name, p)
		}
	}
}

// tools.linux names a [[linux.build]]: a build the host declares needs no
// allowed_images entry; a name it does not build is ignored.
func TestRunnerImageFromRepoTools(t *testing.T) {
	api := &fileAPI{fakeAPI: &fakeAPI{}, body: "tools:\n  linux: [android]\n  windows: [rustup]\n"}
	d := imageDaemon(api)
	d.cfg.Linux.Builds = []config.LinuxBuild{{Name: "android", Packages: []string{"unzip"}}}
	ctx := context.Background()
	if got := d.runnerImage(ctx, grantFor("test")); got != "android" {
		t.Fatalf("build name: %q", got)
	}
	if got := d.repoTools(ctx, grantFor("test").Job, core.Windows); len(got) != 1 || got[0] != "rustup" {
		t.Fatalf("windows tools: %v", got)
	}
	api2 := &fileAPI{fakeAPI: &fakeAPI{}, body: "tools:\n  linux: [nope]\n"}
	d2 := imageDaemon(api2)
	d2.cfg.Linux.Builds = d.cfg.Linux.Builds
	if got := d2.runnerImage(ctx, grantFor("test")); got != "" {
		t.Fatalf("unknown build used: %q", got)
	}
	// Nothing to pick from: the repo file is not even read.
	api3 := &fileAPI{fakeAPI: &fakeAPI{}, body: "tools:\n  linux: [android]\n"}
	if got := imageDaemon(api3).runnerImage(ctx, grantFor("test")); got != "" || api3.calls != 0 {
		t.Fatalf("%q %d", got, api3.calls)
	}
}
