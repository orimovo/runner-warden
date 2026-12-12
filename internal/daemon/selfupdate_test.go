package daemon

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/orimovo/runner-warden/internal/hookapi"
)

func TestSelfUpdate(t *testing.T) {
	oldRun, oldVersion := runUnit, Version
	t.Cleanup(func() { runUnit, Version = oldRun, oldVersion })
	var got []string
	runUnit = func(_ context.Context, args ...string) ([]byte, error) { got = args; return nil, nil }
	Version = "0.17.1"
	d := &Daemon{log: slog.New(slog.DiscardHandler)}

	for _, bad := range []string{"", "latest", "v1.2", "v1.2.3; rm -rf /", "--help", "v0.17.0"} {
		if r := d.selfUpdate(context.Background(), hookapi.UpdateRequest{Version: bad}); r.Error == "" {
			t.Errorf("%q accepted", bad)
		}
	}
	r := d.selfUpdate(context.Background(), hookapi.UpdateRequest{Version: "v0.18.0", RequireSignature: true})
	if r.Error != "" || r.Unit == "" {
		t.Fatalf("%+v", r)
	}
	if !slices.Contains(got, "--require-signature") || !slices.Contains(got, "v0.18.0") || !slices.Contains(got, "--yes") {
		t.Errorf("args %q", got)
	}
}

func TestOlderThan(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v0.17.0", "0.17.1", true}, {"v0.18.0", "0.17.1", false}, {"v0.18.0-rc.1", "v0.18.0", true}, {"v0.17.1", "v0.17.1", false}, {"v1.0.0", "0.99.9", false}} {
		if got := olderThan(c.a, c.b); got != c.want {
			t.Errorf("olderThan(%s, %s) = %v", c.a, c.b, got)
		}
	}
}
