package cloudlink

import (
	"context"
	"testing"
	"time"
)

type updateHost struct {
	*fakeHost
	tag string
}

func (h *updateHost) Update(_ context.Context, tag string) (any, error) { h.tag = tag; return nil, nil }

func TestSignedUpdateActions(t *testing.T) {
	h := &updateHost{fakeHost: &fakeHost{}}
	capName := "read-only"
	a := New("test", "dev", h, func() string { return capName }, nil)
	changed := 0
	a.SetAutoUpdate = func(_ context.Context, enabled bool) error {
		if enabled {
			t.Fatal("expected disable")
		}
		changed++
		return nil
	}
	now := time.Now().Unix()
	send := func(id, action, args string, tamper bool) *Result {
		c := Command{ID: id, HostID: "host", IssuedAt: now, ExpiresAt: now + 60, Action: action, Args: args}
		c.Sign("key")
		if tamper {
			if action == ActSchedule {
				c.Args = `{"enabled":false}`
			} else {
				c.Args = `{"version":"v2.0.0"}`
			}
		}
		return a.handle(context.Background(), "key", "host", c, nil)
	}
	const tag = `{"version":"v1.2.3"}`
	const off = `{"enabled":false}`
	if !send("1", ActUpdate, tag, false).Refused || !send("2", ActSchedule, off, false).Refused {
		t.Fatal("read-only accepted")
	}
	capName = "safe"
	if !send("tamper", ActSchedule, `{"enabled":true}`, true).Refused || changed != 0 {
		t.Fatal("modified schedule was accepted")
	}
	if !send("3", ActUpdate, tag, true).Refused || !send("4", ActSchedule, "{}", false).Refused || !send("5", ActSchedule, `{"enabled":"false"}`, false).Refused || changed != 0 || h.tag != "" {
		t.Fatal("bad request accepted")
	}
	if !send("6", ActUpdate, tag, false).OK || h.tag != "v1.2.3" || !send("7", ActSchedule, off, false).OK || changed != 1 {
		t.Fatal("valid update denied")
	}
}
