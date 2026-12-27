package tartvm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// vmFake is a Mac whose VM is stopped until a launchd agent starts it.
type vmFake struct {
	fakeMac
	exists, running, macDown bool
	agents                   []string
}

func (f *vmFake) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	switch {
	case f.macDown:
		return "", "", -1, errors.New("dial: no route to host")
	case strings.HasSuffix(cmd, " list --format json"):
		if !f.exists {
			return "[]", "", 0, nil
		}
		return `[{"Name":"vm1","Source":"local","Running":` + map[bool]string{true: "true", false: "false"}[f.running] + `}]`, "", 0, nil
	case cmd == "/bin/sh -s" && strings.Contains(stdin, "launchctl bootstrap"):
		f.agents = append(f.agents, stdin)
		f.running = true
		return "started\n", "", 0, nil
	case strings.Contains(cmd, " exec -i ") && !f.running:
		return "", "Error: VM is not running", 1, nil
	}
	return f.fakeMac.Command(ctx, cmd, stdin)
}

func newVMHost(t *testing.T, f *vmFake, now *time.Time) *Host {
	t.Helper()
	h := newTestHost(t, &f.fakeMac, *now)
	h.cfg.Cmd = f
	h.cfg.Now = func() time.Time { return *now }
	h.repairs.Now = h.cfg.Now
	return h
}

// A stopped VM is started under a launchd agent that keeps it up; the host
// comes up once the guest answers.
func TestStoppedVMIsStarted(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &vmFake{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, exists: true}
	h := newVMHost(t, f, &now)
	ctx := context.Background()
	if err := h.Probe(ctx); err == nil {
		t.Fatal("guest down")
	}
	if len(f.agents) != 1 || !strings.Contains(f.agents[0], "<string>vm1</string><string>--no-graphics</string>") ||
		!strings.Contains(f.agents[0], AgentLabel("vm1")) || !strings.Contains(f.agents[0], "<key>KeepAlive</key><true/>") {
		t.Fatalf("agent: %v", f.agents)
	}
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairOK {
		t.Fatalf("%+v", r)
	}
	if err := h.Probe(ctx); err != nil || !h.Up() {
		t.Fatalf("up once started: %v", err)
	}
}

// A VM that is running but silent is a failure only after its boot grace; a
// missing VM is a failure; an unreachable Mac is only pending.
func TestVMRepairFailures(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ctx := context.Background()

	f := &vmFake{fakeMac: fakeMac{guestAt: now}, macDown: true}
	h := newVMHost(t, f, &now)
	_ = h.Probe(ctx)
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairPending {
		t.Fatalf("mac down: %+v", r)
	}

	f = &vmFake{fakeMac: fakeMac{guestAt: now}}
	h = newVMHost(t, f, &now)
	_ = h.Probe(ctx)
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairFailed || !strings.Contains(r.Error, "does not exist") {
		t.Fatalf("missing VM: %+v", r)
	}

	// Started, but the guest never answers.
	f = &vmFake{fakeMac: fakeMac{guestAt: now}, exists: true}
	h = newVMHost(t, f, &now)
	f.agents = nil
	_ = h.Probe(ctx) // starts it
	f.version = ""
	h.cfg.Cmd = silentGuest{f}
	now = now.Add(time.Minute)
	_ = h.Probe(ctx)
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairOK {
		t.Fatalf("booting: %+v", r)
	}
	now = now.Add(vmBootGrace)
	_ = h.Probe(ctx)
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairFailed || !strings.Contains(r.Error, "guest agent") {
		t.Fatalf("silent guest: %+v", r)
	}
}

// A guest that went silent and answers again clears the failed step, so status
// stops showing it and a later outage starts with a fresh backoff.
func TestVMFailureClearsWhenGuestAnswers(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	f := &vmFake{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, exists: true, running: true}
	h := newVMHost(t, f, &now)
	h.cfg.Cmd = silentGuest{f}
	_ = h.Probe(ctx)
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairFailed {
		t.Fatalf("silent guest: %+v", r)
	}
	h.cfg.Cmd = f
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := h.repairs.Get("mac", stepVM); r.State != core.RepairOK || r.Error != "" || r.Attempts != 0 {
		t.Fatalf("guest answers again: %+v", r)
	}
}

// silentGuest answers on the Mac but never from the guest.
type silentGuest struct{ f *vmFake }

func (s silentGuest) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	if strings.Contains(cmd, " exec -i ") {
		return "", "", -1, errors.New("guest agent timeout")
	}
	return s.f.Command(ctx, cmd, stdin)
}

// Starting the VM and running macos.setup are operations a restart waits
// for; neither starts while a restart waits.
func TestVMStartAndSetupAreGuarded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &vmFake{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, exists: true}
	h := newVMHost(t, f, &now)
	refuse := true
	var began []string
	h.cfg.Guard = func(name string) (func(), error) {
		if refuse {
			return nil, errors.New("restarting")
		}
		began = append(began, name)
		return func() {}, nil
	}
	ctx := context.Background()
	_ = h.Probe(ctx)
	if len(f.agents) != 0 {
		t.Fatal("no VM start while a restart waits")
	}
	h.cfg.Setup = "true\n"
	if err := h.ensureSetup(ctx); err == nil {
		t.Fatal("setup waits for the restart")
	}
	if r, ok := h.repairs.Get("mac", core.StepMacSetup); ok && r.State == core.RepairFailed {
		t.Fatalf("waiting is not a failure: %+v", r)
	}
	refuse = false
	_ = h.Probe(ctx)
	if len(f.agents) != 1 || len(began) == 0 || began[0] != "mac vm start" {
		t.Fatalf("started under the guard: %v %d", began, len(f.agents))
	}
	if err := h.ensureSetup(ctx); err != nil || began[len(began)-1] != "macos setup" {
		t.Fatalf("setup under the guard: %v %v", began, err)
	}
}
