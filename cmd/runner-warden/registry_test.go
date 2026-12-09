package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/registry"

	"github.com/orimovo/runner-warden/images"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/registryauth"
)

const testSecret = "s3cret-value"

// testInstance points an instance's files at a temp dir and returns it.
func testInstance(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldDir, oldInst := instanceDir, instanceFlag
	instanceDir = func(string) string { return dir }
	instanceFlag = "rw-test-instance"
	t.Cleanup(func() { instanceDir, instanceFlag = oldDir, oldInst })
	return dir
}

func runRegistry(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := registryCmd()
	c.SetArgs(args)
	c.SetIn(strings.NewReader(stdin))
	c.SetOut(&out)
	c.SetErr(&out)
	err := c.ExecuteContext(context.Background())
	return out.String(), err
}

func TestRegistryLoginStoresAVerifiedSignIn(t *testing.T) {
	dir := testInstance(t)
	var seen []registry.AuthConfig
	var refuse error
	old := registryLogin
	registryLogin = func(_ context.Context, _ string, a registry.AuthConfig) error {
		seen = append(seen, a)
		return refuse
	}
	t.Cleanup(func() { registryLogin = old })

	out, err := runRegistry(t, testSecret+"\n", "login", "https://GHCR.io/", "-u", "me", "--password-stdin")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, testSecret) {
		t.Fatal("the secret must never be printed")
	}
	if len(seen) != 1 || seen[0].Password != testSecret || seen[0].ServerAddress != "ghcr.io" {
		t.Fatalf("the registry must be asked first: %d calls", len(seen))
	}
	store, err := registryauth.Load(filepath.Join(dir, registryauth.FileName))
	if err != nil || store["ghcr.io"] != (registryauth.Entry{Username: "me", Password: testSecret}) {
		t.Fatalf("stored hosts %v err %v", store.Hosts(), err)
	}
	if st, _ := os.Stat(filepath.Join(dir, registryauth.FileName)); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}

	out, err = runRegistry(t, "", "list")
	if err != nil || !strings.Contains(out, "ghcr.io") || strings.Contains(out, testSecret) {
		t.Fatalf("list shows hosts, never secrets (err %v)", err)
	}

	// A refused sign-in is not stored.
	refuse = errors.New("unauthorized")
	if _, err := runRegistry(t, "wrong\n", "login", "docker.io", "-u", "me", "--password-stdin"); err == nil {
		t.Fatal("a refused sign-in must error")
	}
	store, _ = registryauth.Load(filepath.Join(dir, registryauth.FileName))
	if _, ok := store["docker.io"]; ok || len(store) != 1 {
		t.Fatalf("stored hosts %v", store.Hosts())
	}
	// --no-verify skips the check.
	if _, err := runRegistry(t, "x\n", "login", "docker.io", "-u", "me", "--password-stdin", "--no-verify"); err != nil || len(seen) != 2 {
		t.Fatalf("err %v, registry asked %d times", err, len(seen))
	}

	if _, err := runRegistry(t, "", "logout", "ghcr.io"); err != nil {
		t.Fatal(err)
	}
	store, _ = registryauth.Load(filepath.Join(dir, registryauth.FileName))
	if _, ok := store["ghcr.io"]; ok {
		t.Fatal("logout must forget the sign-in")
	}
	if _, err := runRegistry(t, "", "logout", "ghcr.io"); err == nil {
		t.Fatal("logging out twice must say there was nothing")
	}
}

func TestRegistryLoginInputs(t *testing.T) {
	dir := testInstance(t)
	old := registryLogin
	registryLogin = func(context.Context, string, registry.AuthConfig) error { return nil }
	t.Cleanup(func() { registryLogin = old })

	for name, tc := range map[string]struct {
		stdin string
		args  []string
	}{
		"no source":            {"x\n", []string{"login", "ghcr.io", "-u", "me"}},
		"both sources":         {"x\n", []string{"login", "ghcr.io", "-u", "me", "--password-stdin", "--github-token"}},
		"no user":              {"x\n", []string{"login", "ghcr.io", "--password-stdin"}},
		"empty password":       {"\n", []string{"login", "ghcr.io", "-u", "me", "--password-stdin"}},
		"no token file":        {"", []string{"login", "ghcr.io", "--github-token"}},
		"password as argument": {"", []string{"login", "ghcr.io", "-u", "me", "--password", "x"}},
	} {
		if _, err := runRegistry(t, tc.stdin, tc.args...); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, registryauth.FileName)); err == nil {
		t.Fatal("nothing may be stored on bad input")
	}

	// --github-token reuses the instance's token, before a config exists.
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(testSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runRegistry(t, "", "login", "ghcr.io", "--github-token"); err != nil {
		t.Fatal(err)
	}
	store, _ := registryauth.Load(filepath.Join(dir, registryauth.FileName))
	if store["ghcr.io"].Password != testSecret || store["ghcr.io"].Username == "" {
		t.Fatal("the instance token must be stored for ghcr.io")
	}
}

func newSetupConfig() *config.Config {
	return &config.Config{
		Prefix: "my-ci", Linux: config.Linux{Enabled: true},
		Limits:  config.Limits{MemoryBudget: 4 << 30},
		Targets: []config.Target{{Org: "acme"}},
	}
}

func choose(t *testing.T, cfg *config.Config, o setupOpts, answers string) (imageSetup, error) {
	t.Helper()
	var out bytes.Buffer
	return chooseImage(&out, bufio.NewReader(strings.NewReader(answers)), cfg, o, answers != "")
}

func TestSetupChoosesTheImage(t *testing.T) {
	dir := testInstance(t)
	example := filepath.Join(dir, "Dockerfile")

	for name, tc := range map[string]struct {
		o                       setupOpts
		answers                 string
		image, base, dockerfile string
		writes                  bool
	}{
		"flag image":       {o: setupOpts{image: "ghcr.io/me/r:1"}, image: "ghcr.io/me/r:1"},
		"flag base":        {o: setupOpts{baseImage: "debian:12"}, base: "debian:12"},
		"flag dockerfile":  {o: setupOpts{dockerfile: "/srv/Dockerfile"}, dockerfile: "/srv/Dockerfile"},
		"flag example":     {o: setupOpts{exampleDockerfile: true}, dockerfile: example, writes: true},
		"unattended":       {},
		"asked: default":   {answers: "\n"},
		"asked: own image": {answers: "2\nghcr.io/me/r:2\n", image: "ghcr.io/me/r:2"},
		"asked: base":      {answers: "3\n\n", base: "ubuntu:24.04"},
		"asked: example":   {answers: "9\n4\n", dockerfile: example, writes: true},
	} {
		cfg := newSetupConfig()
		s, err := choose(t, cfg, tc.o, tc.answers)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		l := cfg.Linux
		if l.Image != tc.image || l.Base != tc.base || l.Dockerfile != tc.dockerfile || (s.examplePath != "") != tc.writes {
			t.Errorf("%s: image %q base %q dockerfile %q example %q", name, l.Image, l.Base, l.Dockerfile, s.examplePath)
		}
		if _, err := os.Stat(example); err == nil {
			t.Fatalf("%s: nothing may be written before the plan is confirmed", name)
		}
	}

	if _, err := choose(t, newSetupConfig(), setupOpts{image: "a", baseImage: "b"}, ""); err == nil {
		t.Fatal("two image flags must error")
	}
	// A config that already names an image is not asked about; a flag still changes it.
	cfg := newSetupConfig()
	cfg.Linux.Base = "debian:12"
	if _, err := choose(t, cfg, setupOpts{}, "2\nother\n"); err != nil || cfg.Linux.Base != "debian:12" || cfg.Linux.Image != "" {
		t.Fatalf("re-run changed the image: %+v %v", cfg.Linux, err)
	}
	if _, err := choose(t, cfg, setupOpts{image: "ghcr.io/me/r:3"}, ""); err != nil || cfg.Linux.Base != "" || cfg.Linux.Image != "ghcr.io/me/r:3" {
		t.Fatalf("a flag must replace the old choice: %+v %v", cfg.Linux, err)
	}
}

func TestSetupWritesTheExampleOnce(t *testing.T) {
	dir := testInstance(t)
	example := filepath.Join(dir, "Dockerfile")
	cfg := newSetupConfig()
	s, err := choose(t, cfg, setupOpts{exampleDockerfile: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	// The plan can be validated before the file exists.
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.Linux.RunnerImage(), "runner-warden-image/") {
		t.Fatalf("runner image %q", cfg.Linux.RunnerImage())
	}
	var out bytes.Buffer
	if err := s.apply(&out, cfg, "tok"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(example) //nolint:gosec // test temp dir
	if err != nil || string(got) != images.ExampleDockerfile {
		t.Fatalf("example not written: %v", err)
	}
	// An edited file is kept by a later run.
	if err := os.WriteFile(example, []byte("FROM mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = newSetupConfig()
	s, err = choose(t, cfg, setupOpts{exampleDockerfile: true}, "")
	if err != nil || s.examplePath != "" || cfg.Linux.Dockerfile != example {
		t.Fatalf("setup %+v err %v", s, err)
	}
	if err := s.apply(&out, cfg, "tok"); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(example) //nolint:gosec // test temp dir
	if string(got) != "FROM mine\n" {
		t.Fatal("an existing Dockerfile must not be overwritten")
	}
}

func TestExampleDockerfileIsARunnerImage(t *testing.T) {
	df := images.ExampleDockerfile
	if !strings.Contains(df, "\nFROM "+config.DefaultLinuxImage+"\n") || !strings.HasSuffix(strings.TrimSpace(df), "USER runner") {
		t.Fatal("the example must start from GitHub's runner image and end as the runner user")
	}
}

func TestSetupChecksImageAccess(t *testing.T) {
	dir := testInstance(t)
	type call struct{ ref, auth string }
	var calls []call
	var public bool
	var tokenWorks bool
	var unreachable error
	old := imageAccess
	imageAccess = func(_ context.Context, _, ref, auth string) error {
		calls = append(calls, call{ref, auth})
		switch {
		case unreachable != nil:
			return unreachable
		case public, auth != "" && tokenWorks:
			return nil
		}
		return errors.New("unauthorized: authentication required")
	}
	var local, ghcrLogin bool
	oldLocal := imageLocal
	imageLocal = func(context.Context, string, string) bool { return local }
	t.Cleanup(func() { imageAccess, imageLocal = old, oldLocal })

	check := func(cfg *config.Config, answers string) (imageSetup, string, error) {
		var s imageSetup
		var out bytes.Buffer
		calls = nil
		cfg.ApplyDefaults()
		err := checkImageAccess(context.Background(), &out, bufio.NewReader(strings.NewReader(answers)), cfg, testSecret, &s, answers != "", ghcrLogin)
		if strings.Contains(out.String(), testSecret) {
			t.Fatal("the token must never be printed")
		}
		return s, out.String(), err
	}
	private := func(image, base string) *config.Config {
		c := newSetupConfig()
		c.Linux.Image, c.Linux.Base = image, base
		c.GitHub.Registry = config.RegistryOff // the opt-in flow below; the default is checked after it
		return c
	}

	// Public image: fine, anonymous, nothing stored.
	public = true
	if s, _, err := check(newSetupConfig(), ""); err != nil || s.loginHost != "" || len(calls) != 1 || calls[0].auth != "" || calls[0].ref != config.DefaultLinuxImage {
		t.Fatalf("public: %+v %v %v", s, calls, err)
	}
	// The base image is what gets checked when one is set.
	if _, _, err := check(private("", "ghcr.io/me/base:1"), ""); err != nil || calls[0].ref != "ghcr.io/me/base:1" {
		t.Fatalf("base: %v %v", calls, err)
	}
	public = false

	// Private at GitHub's registry, the instance token can read it.
	tokenWorks = true
	// Unattended, the token is stored only when asked for by flag.
	if s, _, err := check(private("ghcr.io/me/r:1", ""), ""); err == nil || s.loginHost != "" {
		t.Fatalf("unattended without the flag must stop and store nothing: %+v %v", s, err)
	}
	ghcrLogin = true
	s, _, err := check(private("ghcr.io/me/r:1", ""), "")
	if err != nil || s.loginHost != "ghcr.io" || len(calls) != 2 {
		t.Fatalf("unattended with the flag: %+v %v %v", s, calls, err)
	}
	ghcrLogin = false
	if s, _, err := check(private("ghcr.io/me/r:1", ""), "y\n"); err != nil || s.loginHost != "ghcr.io" {
		t.Fatalf("yes: %+v %v", s, err)
	}
	if s, _, err := check(private("ghcr.io/me/r:1", ""), "n\n"); err == nil || s.loginHost != "" {
		t.Fatalf("no: %+v %v", s, err)
	}
	if _, err := os.Stat(filepath.Join(dir, registryauth.FileName)); err == nil {
		t.Fatal("the check itself stores nothing")
	}
	// Applying stores the token as the sign-in; the next check passes with it alone.
	var out bytes.Buffer
	cfg := private("ghcr.io/me/r:1", "")
	cfg.ApplyDefaults()
	if err := s.apply(&out, cfg, testSecret); err != nil {
		t.Fatal(err)
	}
	if err := (imageSetup{loginHost: "ghcr.io"}).apply(&out, cfg, testSecret); err != nil || strings.Contains(out.String(), testSecret) {
		t.Fatalf("apply: %v", err)
	}
	if s, _, err := check(private("ghcr.io/me/r:1", ""), ""); err != nil || s.loginHost != "" || len(calls) != 1 || calls[0].auth == "" {
		t.Fatalf("stored sign-in: %+v %v %v", s, calls, err)
	}

	// Refused with the token too, or at another registry: setup stops.
	tokenWorks = false
	if err := os.Remove(filepath.Join(dir, registryauth.FileName)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := check(private("ghcr.io/me/r:1", ""), ""); err == nil {
		t.Fatal("a private image nobody can read must stop setup")
	}
	tokenWorks = true
	if s, _, err := check(private("registry.example.com/r:1", ""), ""); err == nil || s.loginHost != "" || len(calls) != 1 {
		t.Fatalf("the GitHub token must not be offered to another registry: %+v %v %v", s, calls, err)
	}
	// By default ghcr.io pulls use the GitHub sign-in: no question, nothing stored.
	byDefault := newSetupConfig()
	byDefault.Linux.Image = "ghcr.io/me/r:1"
	if s, outText, err := check(byDefault, ""); err != nil || s.loginHost != "" || !strings.Contains(outText, "pulled with the GitHub sign-in") {
		t.Fatalf("default: %+v %q %v", s, outText, err)
	}
	if _, err := os.Stat(filepath.Join(dir, registryauth.FileName)); err == nil {
		t.Fatal("the default stores nothing")
	}
	// Refused but on this host already (built here, never pushed): carry on.
	local = true
	if s, _, err := check(private("my-local-runner:1", ""), ""); err != nil || s.loginHost != "" {
		t.Fatalf("a local image must not stop setup: %+v %v", s, err)
	}
	local = false
	// An unreachable registry or Docker is a warning, not a stop.
	unreachable = errors.New("dial unix /var/run/docker.sock: connect: no such file")
	if _, _, err := check(private("ghcr.io/me/r:1", ""), ""); err != nil {
		t.Fatalf("unreachable: %v", err)
	}
	// A Dockerfile is left to its build.
	cfg = newSetupConfig()
	cfg.Linux.SetRunnerImage("", "", "/x/Dockerfile", "FROM a\n")
	if _, _, err := check(cfg, ""); err != nil || len(calls) != 0 {
		t.Fatalf("dockerfile: %v %v", calls, err)
	}
}
