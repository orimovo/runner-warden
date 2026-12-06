package docker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/registryauth"
)

func signIn(t *testing.T, b *Backend, host string) {
	t.Helper()
	b.cfg.RegistryAuthFile = filepath.Join(shortDir(t), registryauth.FileName)
	if err := (registryauth.Store{host: {Username: "u", Password: "p"}}).Save(b.cfg.RegistryAuthFile); err != nil {
		t.Fatal(err)
	}
}

func TestPullsUseTheRegistrySignIn(t *testing.T) {
	ctx := context.Background()
	api := &fakeAPI{missing: map[string]bool{"ghcr.io/o/job:1": true}}
	b := testBackend(t, api)
	b.cfg.Image = "ghcr.io/o/runner:1"
	if err := b.Prepare(ctx); err != nil || len(api.pullAuths) != 1 || api.pullAuths[0] != "" {
		t.Fatalf("without a sign-in the pull is anonymous: %v %v", api.pullAuths, err)
	}
	// A sign-in stored while running is used by the next pull.
	signIn(t, b, "ghcr.io")
	if err := b.Prepare(ctx); err != nil || api.pullAuths[1] == "" {
		t.Fatalf("default image pull must carry the sign-in: %v %v", api.pullAuths, err)
	}
	if err := b.EnsureImage(ctx, "ghcr.io/o/job:1"); err != nil || api.pullAuths[2] == "" {
		t.Fatalf("job image pull must carry the sign-in: %v %v", api.pullAuths, err)
	}
	api.missing["quay.io/o/other:1"] = true
	if err := b.EnsureImage(ctx, "quay.io/o/other:1"); err != nil || api.pullAuths[3] != "" {
		t.Fatalf("another registry gets no sign-in: %v %v", api.pullAuths, err)
	}
}

func TestRefusedPullNamesTheFix(t *testing.T) {
	const ref = "ghcr.io/o/private:1"
	api := &fakeAPI{pullErr: errors.New("Error response from daemon: denied"), missing: map[string]bool{ref: true}}
	b := testBackend(t, api)
	b.cfg.Image = ref
	err := b.Prepare(context.Background())
	if err == nil || !errors.Is(err, api.pullErr) || !strings.Contains(err.Error(), "registry login ghcr.io") {
		t.Fatalf("want the refusal wrapped with the command that fixes it, got %v", err)
	}
	api.pullErr = errors.New("dial tcp: i/o timeout")
	if err := b.Prepare(context.Background()); err == nil || strings.Contains(err.Error(), "registry login") {
		t.Fatalf("an unreachable registry is not a sign-in problem: %v", err)
	}
}

func TestPrepareBuildsTheDefaultImage(t *testing.T) {
	ctx := context.Background()
	const own, child = "runner-warden-image/base:abc", "runner-warden-build/desk:def"
	api := &fakeAPI{missing: map[string]bool{own: true, child: true}, createdAt: map[string]string{}}
	b := testBackend(t, api)
	signIn(t, b, "docker.io")
	b.cfg.Image = own
	b.cfg.Builds = map[string]string{own: "FROM ubuntu:24.04\n", child: "FROM " + own + "\nRUN true\n"}

	// A build on top of the default image builds the default image first.
	if err := b.EnsureImage(ctx, child); err != nil {
		t.Fatal(err)
	}
	if len(api.builds) != 2 || !strings.HasPrefix(api.builds[0], own+"\n") || !strings.HasPrefix(api.builds[1], child+"\n") {
		t.Fatalf("build order %q", api.builds)
	}
	if len(api.pulls) != 0 {
		t.Fatalf("a built image is never pulled: %v", api.pulls)
	}
	if o := api.buildOpts[0]; len(o.AuthConfigs) != 1 || o.NoCache || o.PullParent {
		t.Fatalf("first build: sign-ins %d, no-cache %v, pull %v", len(o.AuthConfigs), o.NoCache, o.PullParent)
	}

	// Present and recent: nothing to do.
	api.createdAt[own] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	if err := b.Prepare(ctx); err != nil || len(api.builds) != 2 {
		t.Fatalf("builds %d err %v", len(api.builds), err)
	}
	api.createdAt[own] = time.Now().Add(-2 * builtImageMaxAge).Format(time.RFC3339Nano)
	// Old: rebuilt from scratch, base image pulled again, and the image
	// built on top of it rebuilt too (its parent exists only here: no pull).
	if err := b.Prepare(ctx); err != nil || len(api.builds) != 4 {
		t.Fatalf("builds %d err %v", len(api.builds), err)
	}
	if o := api.buildOpts[2]; !o.NoCache || !o.PullParent || o.Tags[0] != own {
		t.Fatalf("refresh build: %v no-cache %v, pull %v", o.Tags, o.NoCache, o.PullParent)
	}
	if o := api.buildOpts[3]; !o.NoCache || o.PullParent || o.Tags[0] != child {
		t.Fatalf("child refresh build: %v no-cache %v, pull %v", o.Tags, o.NoCache, o.PullParent)
	}
	// A failed refresh keeps the image there is.
	api.buildErr = "network down"
	if err := b.Prepare(ctx); err != nil {
		t.Fatalf("a failed refresh must not stop the start: %v", err)
	}
	// Missing and unbuildable: the start fails.
	api.missing[own] = true
	if err := b.Prepare(ctx); err == nil {
		t.Fatal("a missing image that cannot be built must error")
	}
}
