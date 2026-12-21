package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

func TestControlAnswersWhileStarting(t *testing.T) {
	d := &Daemon{cfg: &config.Config{Instance: "home-ci"}}
	d.setStarting("probing linked hosts")
	h := d.controlHandlers()
	st, err := h.Status(context.Background())
	if rep, ok := st.(StatusReport); err != nil || !ok || rep.Starting != "probing linked hosts" || rep.Instance != "home-ci" {
		t.Fatalf("status while starting: %+v %v", st, err)
	}
	if err := h.Drain(true); !errors.Is(err, errStarting) {
		t.Fatalf("drain while starting: %v", err)
	}
	if r := h.Cleanup(context.Background(), hookapi.CleanupRequest{DryRun: true}); r.Error == "" {
		t.Fatal("cleanup while starting must be refused")
	}
}

// slowBackend prepares until its context ends, like a host that is slow to
// answer.
type slowBackend struct {
	*fakeBackend
	preparing chan struct{}
}

func (b slowBackend) Prepare(ctx context.Context) error {
	close(b.preparing)
	<-ctx.Done()
	return ctx.Err()
}

func TestRestartDuringStartupIsNotAFailedStart(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "rw") // short: a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	b := slowBackend{&fakeBackend{}, make(chan struct{})}
	d := testDaemon(t, b.fakeBackend, &fakeAPI{})
	d.backends = map[core.OS]core.Backend{core.Linux: b}
	// The control socket goes under dir instead of the run folder.
	if d.cfg.Instance, err = filepath.Rel(config.RunDir, filepath.Join(dir, "s")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- d.Run(context.Background()) }()
	select {
	case <-b.preparing:
	case err := <-done:
		t.Fatalf("Run ended early: %v", err)
	}
	d.RequestRestart("test")
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("Run = %v, want ErrRestart", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not end")
	}
}
