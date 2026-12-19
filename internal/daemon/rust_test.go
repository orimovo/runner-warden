package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/scheduler"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// rustAPI serves rust-toolchain files per path.
type rustAPI struct {
	*fakeAPI
	mu    sync.Mutex
	files map[string]string
	errs  map[string]error
	paths []string
}

func (f *rustAPI) GetFile(_ context.Context, _, _, p, _ string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, p)
	if err := f.errs[p]; err != nil {
		return nil, "", err
	}
	if b, ok := f.files[p]; ok {
		return []byte(b), "", nil
	}
	return nil, "", gh.ErrNotFound
}

const pinned = "[toolchain]\nchannel = \"1.91.1\"\n"

func rustDaemon(api *rustAPI) *Daemon {
	cfg := &config.Config{Instance: "t"}
	return &Daemon{cfg: cfg, log: slog.New(slog.DiscardHandler), rest: api, backends: map[core.OS]core.Backend{}}
}

func TestRepoRustFoundNotFoundInvalidAndFetchError(t *testing.T) {
	ctx := context.Background()
	j := grantFor("x").Job

	api := &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": pinned}}
	d := rustDaemon(api)
	if r := d.repoRust(ctx, j); r == nil || r.Channel != "1.91.1" {
		t.Fatalf("%+v", r)
	}
	d.repoRust(ctx, j)
	if len(api.paths) != 1 {
		t.Fatalf("a found pin is cached: %v", api.paths)
	}

	api = &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain": "stable\n"}}
	d = rustDaemon(api)
	if r := d.repoRust(ctx, j); r == nil || r.Channel != "stable" || len(api.paths) != 2 {
		t.Fatalf("legacy file is tried second: %+v %v", r, api.paths)
	}

	api = &rustAPI{fakeAPI: &fakeAPI{}}
	d = rustDaemon(api)
	first, second := d.repoRust(ctx, j), d.repoRust(ctx, j)
	if first != nil || second != nil || len(api.paths) != len(toolchain.RustPaths) {
		t.Fatalf("not found is cached: %v", api.paths)
	}

	api = &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"$(id)\"\n"}}
	d = rustDaemon(api)
	first, second = d.repoRust(ctx, j), d.repoRust(ctx, j)
	if first != nil || second != nil || len(api.paths) != 1 {
		t.Fatalf("invalid is none, cached once: %v", api.paths)
	}

	api = &rustAPI{fakeAPI: &fakeAPI{}, errs: map[string]error{"rust-toolchain.toml": errors.New("boom")}}
	d = rustDaemon(api)
	d.repoRust(ctx, j)
	d.repoRust(ctx, j)
	if len(api.paths) != 2 {
		t.Fatalf("a fetch error is not cached: %v", api.paths)
	}
}

// rustBackend counts installs.
type rustBackend struct {
	*fakeBackend
	mu   sync.Mutex
	reqs []toolchain.RustInstall
	out  toolchain.Outcome
	err  error
}

func (b *rustBackend) PreinstallRust(_ context.Context, r toolchain.RustInstall) (toolchain.Outcome, error) {
	b.mu.Lock()
	b.reqs = append(b.reqs, r)
	b.mu.Unlock()
	return b.out, b.err
}

func linuxLane() scheduler.LaneKey {
	return scheduler.LaneKey{ScaleSetKey: core.ScaleSetKey{OS: core.Linux}, Lane: 1}
}

func preinstallDaemon(api *rustAPI, b core.Backend) *Daemon {
	d := rustDaemon(api)
	d.backends[core.Linux] = b
	return d
}

func TestPreinstallRustAsksTheBackendWithRepoPin(t *testing.T) {
	api := &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": pinned}}
	b := &rustBackend{fakeBackend: &fakeBackend{}, out: toolchain.Installed}
	d := preinstallDaemon(api, b)
	d.preinstallRust(context.Background(), linuxLane(), grantFor("x"), "acme/app", "img:1")
	if len(b.reqs) != 1 {
		t.Fatalf("%v", b.reqs)
	}
	r := b.reqs[0]
	if r.Channel != "1.91.1" || r.Image != "img:1" || r.Key == "" || len(r.Args) == 0 || r.Dir == "" {
		t.Fatalf("%+v", r)
	}
}

func TestPreinstallRustSkips(t *testing.T) {
	pin := map[string]string{"rust-toolchain.toml": pinned}
	for name, tc := range map[string]struct {
		files  map[string]string
		scope  string
		os     core.OS
		caches []config.Cache
	}{
		"no pin":         {files: nil, scope: "acme/app", os: core.Linux},
		"no scope":       {files: pin, scope: "", os: core.Linux},
		"not linux":      {files: pin, scope: "acme/app", os: core.MacOS},
		"operator cache": {files: pin, scope: "acme/app", os: core.Linux, caches: []config.Cache{{Env: "RUSTUP_HOME"}}},
	} {
		api := &rustAPI{fakeAPI: &fakeAPI{}, files: tc.files}
		b := &rustBackend{fakeBackend: &fakeBackend{}}
		d := preinstallDaemon(api, b)
		d.cfg.Caches = tc.caches
		l := linuxLane()
		l.OS = tc.os
		d.preinstallRust(context.Background(), l, grantFor("x"), tc.scope, "")
		if len(b.reqs) != 0 {
			t.Errorf("%s: installed", name)
		}
	}
}

func TestPreinstallRustFailureNeverBlocks(t *testing.T) {
	api := &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": pinned}}
	b := &rustBackend{fakeBackend: &fakeBackend{}, err: errors.New("docker down")}
	d := preinstallDaemon(api, b)
	d.preinstallRust(context.Background(), linuxLane(), grantFor("x"), "acme/app", "") // returns, no panic
	if len(b.reqs) != 1 {
		t.Fatal("should have tried")
	}
	b.out, b.err = toolchain.NoRustup, nil
	d.preinstallRust(context.Background(), linuxLane(), grantFor("x"), "acme/app", "")
}

// poolBackend is a remote-capable backend.
type poolBackend struct {
	*fakeBackend
	hosts []string
}

func (b *poolBackend) PreinstallRust(_ context.Context, host string, _ toolchain.RustInstall) (toolchain.Outcome, bool, error) {
	b.hosts = append(b.hosts, host)
	return toolchain.Installed, true, nil
}

func TestPreinstallRustRemoteHostIsMemoised(t *testing.T) {
	api := &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": pinned}}
	b := &poolBackend{fakeBackend: &fakeBackend{}}
	d := preinstallDaemon(api, b)
	g := grantFor("x")
	g.Host = "pc"
	for range 3 {
		d.preinstallRust(context.Background(), linuxLane(), g, "acme/app", "")
	}
	if len(b.hosts) != 1 || b.hosts[0] != "pc" {
		t.Fatalf("a finished remote install is not asked again: %v", b.hosts)
	}
}

func TestRustPinForWindowsAndMac(t *testing.T) {
	api := &rustAPI{fakeAPI: &fakeAPI{}, files: map[string]string{"rust-toolchain.toml": pinned}}
	d := rustDaemon(api)
	p := d.rustPin(context.Background(), grantFor("x").Job)
	if p == nil || p.Channel != "1.91.1" || p.Key == "" || len(p.Args) == 0 {
		t.Fatalf("%+v", p)
	}
	if d := rustDaemon(&rustAPI{fakeAPI: &fakeAPI{}}); d.rustPin(context.Background(), grantFor("x").Job) != nil {
		t.Fatal("no pin")
	}
}
