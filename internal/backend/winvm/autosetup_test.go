package winvm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// A [[windows.host]] that arrives by config sync is set up by the service:
// it takes no job until then, a failure is shown and retried with backoff,
// and the outcome is recorded so a restart does not redo it.
func TestNewHostIsSetUpAutomatically(t *testing.T) {
	f := newHostFixture(t)
	delete(f.pool.setupKeys, "pc") // a host nobody has set up
	now := time.Now()
	f.pool.now = func() time.Time { return now }
	tgt := core.Target{Owner: "o"}

	if got := f.pool.HostSetupPending(); len(got) != 0 {
		t.Fatalf("a down host is not set up: %v", got)
	}
	if r, _ := f.pool.repairs.Get("pc", core.StepHostSetup); r.State != core.RepairPending {
		t.Fatalf("a down host waits: %+v", r)
	}
	f.setUp("pc", now)
	f.pool.Release("a")
	if vm, ok := f.pool.PickNamed("pc", tgt); ok {
		t.Fatalf("a host that was never set up takes no job, got %q", vm)
	}
	if got := f.pool.HostSetupPending(); len(got) != 1 || got[0] != "pc" {
		t.Fatalf("pending %v", got)
	}

	baselineFails := true
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "runner-warden baseline") && baselineFails {
			return "", "no route to github.com", 1, nil
		}
		return defaultGuest(s)
	}
	if err := f.pool.AutoSetupHost(context.Background(), "pc"); err == nil {
		t.Fatal("baseline failure must be an error")
	}
	r, _ := f.pool.repairs.Get("pc", core.StepHostSetup)
	if r.State != core.RepairFailed || !strings.Contains(r.Error, "no route") || r.NextTry.IsZero() {
		t.Fatalf("failure shown with its retry: %+v", r)
	}
	if got := f.pool.HostSetupPending(); len(got) != 0 {
		t.Fatalf("backoff: %v", got)
	}
	now = now.Add(r.NextTry.Sub(now))
	baselineFails = false
	if got := f.pool.HostSetupPending(); len(got) != 1 {
		t.Fatalf("retry due: %v", got)
	}
	if err := f.pool.AutoSetupHost(context.Background(), "pc"); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.pool.repairs.Get("pc", core.StepHostSetup); r.State != core.RepairOK {
		t.Fatalf("%+v", r)
	}
	if vm, ok := f.pool.PickNamed("pc", tgt); !ok || vm != "pc" {
		t.Fatal("a set-up host takes jobs")
	}
	if b, err := os.ReadFile(f.pool.setupFile("pc")); err != nil || strings.TrimSpace(string(b)) != hostSetupKey() {
		t.Fatalf("recorded: %q %v", b, err)
	}
	if got := f.pool.HostSetupPending(); len(got) != 0 {
		t.Fatalf("current host: %v", got)
	}
}

// A host set up with an older baseline keeps taking jobs while it is set up
// again; a record written by the CLI is picked up.
func TestOutdatedHostKeepsWorkingAndCLIRecordIsSeen(t *testing.T) {
	f := newHostFixture(t)
	f.pool.setupKeys["pc"] = "older"
	f.setUp("pc", time.Now())
	f.pool.Release("a")
	if _, ok := f.pool.PickNamed("pc", core.Target{Owner: "o"}); !ok {
		t.Fatal("an outdated host still takes jobs")
	}
	f.pool.Release("pc")
	if got := f.pool.HostSetupPending(); len(got) != 1 {
		t.Fatalf("outdated host is set up again: %v", got)
	}
	if err := os.MkdirAll(f.pool.vmStateDir("pc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.pool.setupFile("pc"), []byte(hostSetupKey()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.pool.HostSetupPending(); len(got) != 0 {
		t.Fatalf("`windows host-setup` from the CLI counts: %v", got)
	}
}
