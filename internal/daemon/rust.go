package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/scheduler"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

type rustEntry struct {
	r  *toolchain.Rust // nil: nothing pinned, or an invalid file
	at time.Time
}

// rustConfs caches each repo's rust-toolchain per repo and ref.
type rustConfs struct {
	mu sync.Mutex
	m  map[string]rustEntry
}

// rustMemoFor is how long a finished pre-install on a remote host is not
// asked for again (each ask is an SSH call).
const rustMemoFor = time.Hour

// localRust is a local backend that installs toolchains (the Docker backend).
type localRust interface {
	PreinstallRust(ctx context.Context, r toolchain.RustInstall) (toolchain.Outcome, error)
}

// poolRust is a backend that installs on this machine or a remote host.
type poolRust interface {
	PreinstallRust(ctx context.Context, host string, r toolchain.RustInstall) (toolchain.Outcome, bool, error)
}

// repoRust reads the Rust toolchain the job's repo pins (rust-toolchain.toml
// or rust-toolchain at the workflow's ref). nil when it pins none or cannot be
// read: the job runs either way.
func (d *Daemon) repoRust(ctx context.Context, j core.Job) *toolchain.Rust {
	fg, ok := d.rest.(fileGetter)
	if !ok || j.Owner == "" || j.Repo == "" {
		return nil
	}
	repo := j.Owner + "/" + j.Repo
	ref := workflowRef(j)
	key := strings.ToLower(repo) + "@" + ref
	d.rust.mu.Lock()
	e, hit := d.rust.m[key]
	d.rust.mu.Unlock()
	if hit && time.Since(e.at) < repoConfTTL {
		return e.r
	}
	ctx, cancel := context.WithTimeout(ctx, repoConfTimeout)
	defer cancel()
	var r *toolchain.Rust
	for _, p := range toolchain.RustPaths {
		b, _, err := fg.GetFile(ctx, j.Owner, j.Repo, p, ref)
		if errors.Is(err, gh.ErrNotFound) {
			continue
		}
		if err != nil {
			// Not cached: the next job retries.
			d.log.Warn("read rust-toolchain failed, not pre-installing", "repo", repo, "error", err.Error())
			return nil
		}
		if r, err = toolchain.ParseRust(b); err != nil {
			d.log.Warn("invalid rust-toolchain, not pre-installing", "repo", repo, "error", err.Error())
			r = nil
		}
		break
	}
	d.rust.mu.Lock()
	if d.rust.m == nil {
		d.rust.m = map[string]rustEntry{}
	}
	d.rust.m[key] = rustEntry{r: r, at: time.Now()}
	d.rust.mu.Unlock()
	return r
}

// rustPin is the job repo's toolchain as Windows and macOS backends take it;
// they install it on the machine when they start the runner.
func (d *Daemon) rustPin(ctx context.Context, j core.Job) *core.RustPin {
	r := d.repoRust(ctx, j)
	if r == nil {
		return nil
	}
	return &core.RustPin{Channel: r.Channel, Key: r.Key(), Args: r.InstallArgs()}
}

// preinstallRust installs the toolchain the job's repo pins into its
// automatic cache before the runner starts, so parallel jobs do not race to
// install it. It never fails the job: on any problem the job installs the
// toolchain itself, as it would without this.
func (d *Daemon) preinstallRust(ctx context.Context, l scheduler.LaneKey, g scheduler.Grant, scope, image string) {
	if scope == "" || l.OS != core.Linux || !d.cfg.AutoCache.On() {
		return
	}
	for _, c := range d.cfg.Caches {
		if c.Env == "RUSTUP_HOME" {
			return // the operator's own cache wins
		}
	}
	r := d.repoRust(ctx, g.Job)
	if r == nil {
		return
	}
	req := toolchain.RustInstall{
		Dir:   autocache.Dir(AutoCacheDir(d.cfg.Instance), scope),
		Image: image, UID: d.cfg.Linux.RunnerUID,
		Args: r.InstallArgs(), Key: r.Key(), Channel: r.Channel,
		MemBytes: g.MemBytes, CPUSet: g.CPUSet,
	}
	memo := g.Host + "|" + req.Dir + "|" + req.Key
	if g.Host != "" {
		if t, ok := d.rustMemo.Load(memo); ok && time.Since(t.(time.Time)) < rustMemoFor {
			return
		}
	}
	var out toolchain.Outcome
	var err error
	b := d.backends[core.Linux]
	switch t := b.(type) {
	case poolRust:
		var ok bool
		if out, ok, err = t.PreinstallRust(ctx, g.Host, req); !ok {
			return
		}
	case localRust:
		if g.Host != "" {
			return
		}
		out, err = t.PreinstallRust(ctx, req)
	default:
		return
	}
	switch {
	case err != nil:
		d.log.Warn("rust toolchain pre-install failed, the job installs it", "repo", g.Job.Owner+"/"+g.Job.Repo, "channel", r.Channel, "host", g.Host, "error", err.Error())
	case out == toolchain.NoRustup:
		if _, seen := d.rustMemo.LoadOrStore("norustup|"+image, time.Now()); !seen {
			d.log.Info("image has no rustup, not pre-installing rust", "image", image, "host", g.Host)
		}
	default:
		if g.Host != "" {
			d.rustMemo.Store(memo, time.Now())
		}
		if out == toolchain.Installed {
			d.log.Info("rust toolchain installed into cache", "repo", g.Job.Owner+"/"+g.Job.Repo, "channel", r.Channel, "host", g.Host)
		}
	}
}
