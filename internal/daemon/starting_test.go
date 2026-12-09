package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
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
