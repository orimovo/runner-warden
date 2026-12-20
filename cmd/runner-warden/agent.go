package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/backend/docker"
	"github.com/orimovo/runner-warden/internal/backend/linuxhost"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/imagegc"
	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/platform/linux"
	"github.com/orimovo/runner-warden/internal/pulllock"
)

// agentCmd serves one request from a daemon that uses this machine as a
// [[linux.host]]: JSON request on stdin, JSON response on stdout.
func agentCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "agent",
		Short:  "Run one backend operation for a remote daemon (used over SSH)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var req linuxhost.Request
			if err := json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&req); err != nil {
				return fmt.Errorf("agent request: %w", err)
			}
			resp := runAgent(cmd, req)
			return json.NewEncoder(os.Stdout).Encode(resp)
		},
	}
}

func runAgent(cmd *cobra.Command, req linuxhost.Request) linuxhost.Response {
	fail := func(err error) linuxhost.Response {
		r := linuxhost.Dispatch(cmd.Context(), nil, linuxhost.Request{Op: linuxhost.OpPing}, version)
		r.Error = err.Error()
		return r
	}
	if req.Op == linuxhost.OpPing {
		return linuxhost.Dispatch(cmd.Context(), nil, req, version)
	}
	a := req.Config
	if naming.ValidatePrefix(a.Instance) != nil || a.HostID == "" || a.Image == "" {
		return fail(errors.New("agent: instance, host id and image are required"))
	}
	if req.Op == linuxhost.OpCaches {
		return agentCaches(req)
	}
	if req.Op == linuxhost.OpDiskGC {
		return agentDiskGC(cmd.Context(), req)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	slice := naming.Slice(a.Instance)
	if req.Op == linuxhost.OpPrepare {
		if err := linux.EnsureSlice(slice, 0, -1); err != nil {
			return fail(fmt.Errorf("job slice: %w", err))
		}
	}
	var binds []string
	var env map[string]string
	if req.Op == linuxhost.OpPrepare || req.Op == linuxhost.OpStart {
		// Only starts mount caches; preparing them on every call would
		// reset what an operator changed.
		if binds, env, err = prepareCaches(a.Caches); err != nil {
			return fail(err)
		}
	}
	b, err := docker.New(docker.Config{
		Instance:     a.Instance,
		Prefix:       a.Prefix,
		HostID:       a.HostID,
		StateDir:     filepath.Join(config.StateDir, a.Instance),
		Image:        a.Image,
		Slice:        slice,
		RunnerUID:    a.RunnerUID,
		TmpfsSize:    a.TmpfsSize,
		OOMScoreAdj:  a.OOMScoreAdj,
		HookBinary:   exe,
		HookDir:      daemon.HookDir(a.Instance),
		NoHooks:      true,
		AllowedBinds: a.AllowedBinds,
		CacheBinds:   binds,
		CacheEnv:     env,
		Builds:       a.Builds,
		// This host's own sign-ins: none travel over SSH.
		RegistryAuthFile: config.RegistryAuthPath(a.Instance),
		GHCRToken:        func() string { return req.RegistryToken },
		LogLevel:         a.LogLevel,
		Log:              slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		return fail(err)
	}
	if req.Op == linuxhost.OpStart && req.Spec != nil {
		// The runner's automatic cache: made for the runner user, its use
		// recorded here, where this host's caches are trimmed.
		for _, m := range req.Spec.Mounts {
			if strings.HasPrefix(m.HostPath, daemon.AutoCacheDir(a.Instance)+"/") {
				_ = autocache.TouchDir(m.HostPath, a.RunnerUID)
			}
		}
	}
	if req.Op == linuxhost.OpRustup && req.Rust != nil {
		// Only this instance's automatic caches may be written.
		d := filepath.Clean(req.Rust.Dir)
		if !strings.HasPrefix(d, daemon.AutoCacheDir(a.Instance)+"/") || strings.Contains(req.Rust.Dir, "..") {
			return fail(errors.New("rustup: not an automatic cache dir"))
		}
		req.Rust.Dir = d
	}
	return linuxhost.Dispatch(cmd.Context(), b, req, version)
}

// agentCaches measures this machine's automatic caches and trims them.
func agentCaches(req linuxhost.Request) linuxhost.Response {
	resp := linuxhost.Response{Version: version}
	base := daemon.AutoCacheDir(req.Config.Instance)
	inUse := map[string]bool{}
	for _, s := range req.CacheInUse {
		inUse[s] = true
	}
	// Unused toolchains go first, so the sizes below are what is left.
	_, _ = autocache.PruneRustupAll(base, inUse, autocache.RustupKeep, time.Now())
	us, err := autocache.Scan(base)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	if req.CacheMax > 0 {
		gone, err := autocache.Evict(base, us, req.CacheMax, inUse)
		resp.Removed = gone
		if err != nil {
			resp.Error = err.Error()
		}
		us = slices.DeleteFunc(us, func(u autocache.Usage) bool {
			return slices.ContainsFunc(gone, func(g autocache.Usage) bool { return g.Scope == u.Scope })
		})
	}
	resp.Caches = us
	return resp
}

// agentDiskGC plans or runs an image and build cache pass on this machine's
// Docker, with the same rules as the daemon's own pass: nothing a container
// uses, not the runner image, and never while a pull is in flight.
func agentDiskGC(ctx context.Context, req linuxhost.Request) linuxhost.Response {
	resp := linuxhost.Response{Version: version}
	g := req.GC
	if g == nil {
		resp.Error = "diskgc: no options"
		return resp
	}
	dc, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	defer func() { _ = dc.Close() }()
	stateDir := filepath.Join(config.StateDir, req.Config.Instance)
	gc, err := imagegc.New(imagegc.Config{
		Docker:    dc,
		Gates:     []imagegc.PullGate{pulllock.NewGate(pulllock.New(docker.PullLockPath(stateDir)))},
		UnusedFor: g.UnusedFor,
		Protect:   []string{req.Config.Image},
	})
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	out := &linuxhost.DiskGCResult{BuildCacheBytes: -1, Free: -1}
	if g.DryRun {
		p, err := gc.Plan(ctx)
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		out.Images, out.ImageBytes, out.BuildCacheBytes = p.Images, p.ImageBytes, p.BuildCacheBytes
		out.Totals, out.ImagesTotal, out.BuildCacheTotal = true, p.ImagesTotal, p.BuildCacheTotal
	} else {
		var mu sync.Mutex
		ctx := core.WithCmdLog(ctx, func(l string) {
			mu.Lock()
			defer mu.Unlock()
			if len(out.Log) < 500 {
				out.Log = append(out.Log, l)
			}
		})
		r, err := gc.RunWith(ctx, imagegc.RunOptions{Images: g.Images, BuildCache: g.BuildCache})
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		out.Images, out.ImageBytes = len(r.Removed), r.ImageBytes
		if r.AbortedPulls || r.DrainTimedOut {
			out.Note = "a pull was in flight, so the pass stopped early"
		}
	}
	out.Free, out.Size = gc.DiskFree(ctx)
	resp.GC = out
	return resp
}
