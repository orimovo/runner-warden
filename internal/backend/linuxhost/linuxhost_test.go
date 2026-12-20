package linuxhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
)

// fakeBackend records calls; it serves both as a host's agent backend and as
// the pool's local backend.
type fakeBackend struct {
	mu       sync.Mutex
	started  []core.RunnerSpec
	cleaned  []string
	list     []core.Handle
	prepared int
	noDocker bool // Prepare fails until Docker Engine is installed
}

func (f *fakeBackend) Caps() core.Caps { return core.Caps{OS: core.Linux} }
func (f *fakeBackend) Prepare(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noDocker {
		return errors.New("cannot connect to the Docker daemon")
	}
	f.prepared++
	return nil
}
func (f *fakeBackend) Start(_ context.Context, s core.RunnerSpec) (core.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, s)
	return core.Handle{RunnerName: s.Name, BackendID: "c-" + s.Name}, nil
}
func (f *fakeBackend) Stats(_ context.Context, h core.Handle) (core.Usage, error) {
	return core.Usage{Alive: h.BackendID == "c-r1", CPUSeconds: 7}, nil
}
func (f *fakeBackend) Stop(context.Context, core.Handle, time.Duration) error { return nil }
func (f *fakeBackend) Cleanup(_ context.Context, n string) error {
	f.mu.Lock()
	f.cleaned = append(f.cleaned, n)
	f.mu.Unlock()
	return nil
}
func (f *fakeBackend) List(context.Context) ([]core.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.Handle(nil), f.list...), nil
}
func (f *fakeBackend) EnsureImage(context.Context, string) error { return errors.New("no such image") }
func (f *fakeBackend) Adopt(context.Context, core.Handle) error  { return nil }
func (f *fakeBackend) Console(_ context.Context, h core.Handle) ([]console.File, error) {
	if h.BackendID != "c-r1" {
		return nil, errors.New("no such runner")
	}
	return []console.File{{Name: "p_1.log", Size: 3, Data: []byte("hi\n")}}, nil
}
func (f *fakeBackend) Persistent(context.Context) ([]core.PersistentContainer, error) {
	return nil, nil
}

// fakeSSH is a host reached over SSH: it runs agent requests against be.
type fakeSSH struct {
	mu        sync.Mutex
	be        *fakeBackend
	version   string // installed agent version, "" = not installed
	installed []byte
	down      bool
	reqs      []Request

	dockerInstalls int
	aptBroken      bool
	onInstall      func()
}

func (s *fakeSSH) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return "", "", -1, errors.New("dial: no route to host")
	}
	switch {
	case strings.HasSuffix(cmd, " sh -s") && strings.Contains(stdin, "dockerd=yes"):
		s.be.mu.Lock()
		docker := "dockerd=no\ndocker=down"
		if !s.be.noDocker {
			docker = "dockerd=yes\n27.0 systemd"
		}
		s.be.mu.Unlock()
		return "0\nrunning\n" + docker + "\nx86_64\n", "", 0, nil
	case strings.HasSuffix(cmd, " sh -s") && strings.Contains(stdin, "apt-get install"):
		s.dockerInstalls++
		if s.onInstall != nil {
			s.onInstall()
		}
		if s.aptBroken {
			return "", "E: Unable to locate package docker.io", 100, nil
		}
		s.be.mu.Lock()
		s.be.noDocker = false
		s.be.mu.Unlock()
		return "", "", 0, nil
	case strings.HasSuffix(cmd, " uname -m"):
		return map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH] + "\n", "", 0, nil
	case strings.Contains(cmd, " sh -c '"):
		s.installed = []byte(stdin)
		s.version = "v9"
		sum := sha256.Sum256([]byte(stdin))
		return hex.EncodeToString(sum[:]) + "  /usr/local/bin/runner-warden.new\n", "", 0, nil
	case strings.HasSuffix(cmd, "/usr/local/bin/runner-warden agent"):
		if s.version == "" {
			return "", "sh: 1: /usr/local/bin/runner-warden: not found", 127, nil
		}
		var req Request
		if err := json.Unmarshal([]byte(stdin), &req); err != nil {
			return "", err.Error(), 1, nil
		}
		s.reqs = append(s.reqs, req)
		b, _ := json.Marshal(Dispatch(ctx, s.be, req, s.version))
		return string(b) + "\n", "", 0, nil
	}
	return "", "unexpected command " + cmd, 1, nil
}

func newTestHost(t *testing.T, ssh *fakeSSH) *Host {
	t.Helper()
	self := filepath.Join(t.TempDir(), "rw")
	if err := os.WriteFile(self, []byte("binary"), 0o755); err != nil { //nolint:gosec // test binary
		t.Fatal(err)
	}
	return NewHost(HostConfig{
		Name: "pc", Exec: "wsl -u root --", Binary: "/usr/local/bin/runner-warden", Cmd: ssh,
		Agent: AgentConfig{Instance: "main", HostID: "h1", Image: "img"}, Version: "v9", Self: self,
	})
}

func TestProbeInstallsAndPrepares(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{}}
	h := newTestHost(t, ssh)
	if err := h.Probe(context.Background()); err != nil || !h.Up() {
		t.Fatalf("probe: %v up=%v", err, h.Up())
	}
	if string(ssh.installed) != "binary" || ssh.be.prepared != 1 {
		t.Fatalf("installed %q prepared %d", ssh.installed, ssh.be.prepared)
	}
	// Already prepared and current: a probe only pings.
	if err := h.Probe(context.Background()); err != nil || ssh.be.prepared != 1 {
		t.Fatalf("re-probe: %v prepared %d", err, ssh.be.prepared)
	}
	ssh.version = "v8" // the host fell behind: reinstall
	if err := h.Probe(context.Background()); err != nil || ssh.version != "v9" {
		t.Fatalf("upgrade: %v %s", err, ssh.version)
	}
	ssh.down = true
	if err := h.Probe(context.Background()); err == nil || h.Up() {
		t.Fatal("unreachable host must be down")
	}
}

func TestHostStartSendsSpecOnStdin(t *testing.T) {
	ctx := context.Background()
	remote := &fakeBackend{}
	ssh := &fakeSSH{be: remote, version: "v9"}
	h := newTestHost(t, ssh)
	if _, err := h.Start(ctx, core.RunnerSpec{Name: "r1", JITConfig: "j"}); err == nil {
		t.Fatal("a host that never probed is down")
	}
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	hd, err := h.Start(ctx, core.RunnerSpec{Name: "r1", JITConfig: "j", Image: "job-img"})
	if err != nil || hd.BackendID != "c-r1" {
		t.Fatalf("%+v %v", hd, err)
	}
	if got := remote.started[0]; got.JITConfig != "j" || got.Image != "" {
		t.Fatalf("host got %+v (an image it cannot pull falls back to the default)", got)
	}
	if u, err := h.Stats(ctx, hd); err != nil || !u.Alive || u.CPUSeconds != 7 {
		t.Fatalf("stats %+v %v", u, err)
	}
	if err := h.Cleanup(ctx, "r1"); err != nil || len(remote.cleaned) != 1 {
		t.Fatalf("cleanup %v %v", err, remote.cleaned)
	}
}

func TestHostTrimCachesAsksTheAgent(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{}, version: "v9"}
	h := newTestHost(t, ssh)
	_, _, _ = h.TrimCaches(context.Background(), 123, []string{"o"})
	if len(ssh.reqs) != 1 || ssh.reqs[0].Op != OpCaches || ssh.reqs[0].CacheMax != 123 || ssh.reqs[0].CacheInUse[0] != "o" {
		t.Fatalf("%+v", ssh.reqs)
	}
}

func TestHostSendsRegistryTokenOnStdin(t *testing.T) {
	ctx := context.Background()
	ssh := &fakeSSH{be: &fakeBackend{}, version: "v9"}
	h := newTestHost(t, ssh)
	h.cfg.RegistryToken = func() string { return "gho_link" }
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range ssh.reqs {
		if r.RegistryToken != "gho_link" {
			t.Fatalf("%s request without the token", r.Op)
		}
	}
	if strings.Contains(h.agentCmd(), "gho_link") {
		t.Fatal("the token must never be on the command line")
	}
}

func TestHostConsoleAsksTheAgent(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{}}
	h := newTestHost(t, ssh)
	if err := h.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	files, err := h.Console(context.Background(), core.Handle{RunnerName: "r1", BackendID: "c-r1"})
	if err != nil || len(files) != 1 || string(files[0].Data) != "hi\n" {
		t.Fatalf("console: %v %+v", err, files)
	}
	if last := ssh.reqs[len(ssh.reqs)-1]; last.Op != OpConsole || last.Handle == nil || last.Handle.BackendID != "c-r1" {
		t.Fatalf("request %+v", last)
	}
	if _, err := h.Console(context.Background(), core.Handle{RunnerName: "r2", BackendID: "c-r2"}); err == nil || !strings.Contains(err.Error(), "no such runner") {
		t.Fatalf("an unknown runner: %v", err)
	}
}

// A linked machine without Docker Engine gets it installed by the service,
// as `host add --yes` would; a failed install is shown and retried later.
func TestProbeInstallsDockerWhenPrepareFails(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{noDocker: true}, aptBroken: true}
	h := newTestHost(t, ssh)
	now := time.Unix(1_800_000_000, 0)
	h.repairs.Now = func() time.Time { return now }
	ctx := context.Background()
	if err := h.Probe(ctx); err == nil || h.Up() {
		t.Fatal("no docker, no host")
	}
	r := h.Repairs()
	if len(r) != 1 || r[0].State != core.RepairFailed || !strings.Contains(r[0].Error, "Docker Engine") {
		t.Fatalf("failure shown: %+v", r)
	}
	_ = h.Probe(ctx)
	if ssh.dockerInstalls != 1 {
		t.Fatalf("backoff: %d installs", ssh.dockerInstalls)
	}
	now = now.Add(time.Minute)
	ssh.aptBroken = false
	if err := h.Probe(ctx); err != nil || !h.Up() {
		t.Fatalf("installed and prepared: %v", err)
	}
	if r := h.Repairs(); r[0].State != core.RepairOK || ssh.dockerInstalls != 2 {
		t.Fatalf("%+v installs %d", r, ssh.dockerInstalls)
	}
}

func TestUnreachableHostIsNotRepaired(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{}, down: true}
	h := newTestHost(t, ssh)
	_ = h.Probe(context.Background())
	if len(h.Repairs()) != 0 {
		t.Fatalf("%+v", h.Repairs())
	}
}

// guardSpy is an OpGuard that records what ran under it and can refuse.
type guardSpy struct {
	refuse  bool
	running map[string]bool // name -> running now
	began   []string
}

func (g *guardSpy) guard(name string) (func(), error) {
	if g.refuse {
		return nil, errors.New("restarting")
	}
	if g.running == nil {
		g.running = map[string]bool{}
	}
	g.began = append(g.began, name)
	g.running[name] = true
	return func() { g.running[name] = false }, nil
}

// The Docker install runs as an operation a restart waits for, and does not
// start while a restart waits.
func TestDockerInstallIsGuarded(t *testing.T) {
	ssh := &fakeSSH{be: &fakeBackend{noDocker: true}}
	h := newTestHost(t, ssh)
	spy := &guardSpy{refuse: true}
	h.cfg.Guard = spy.guard
	_ = h.Probe(context.Background())
	if ssh.dockerInstalls != 0 || len(h.Repairs()) != 0 {
		t.Fatalf("no install while a restart waits: %d %+v", ssh.dockerInstalls, h.Repairs())
	}
	spy.refuse = false
	var during bool
	ssh.onInstall = func() { during = spy.running["linux host setup"] }
	if err := h.Probe(context.Background()); err != nil || ssh.dockerInstalls != 1 {
		t.Fatalf("installed: %v %d", err, ssh.dockerInstalls)
	}
	if !during || spy.running["linux host setup"] {
		t.Fatal("the install is tracked while it runs and ended after")
	}
}
