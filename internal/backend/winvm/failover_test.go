package winvm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

func TestFailedStartMarksUnreachableHostDown(t *testing.T) {
	noRoute := errors.New("no route")
	for name, tc := range map[string]struct {
		err    error
		wantUp bool
	}{
		"cannot connect":           {&connectError{noRoute}, false},
		"connected, script failed": {noRoute, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHostFixture(t)
			ctx := context.Background()
			f.setUp("pc", time.Now())
			f.ex.handler = func(string, string) (string, string, int, error) { return "", "", -1, tc.err }
			if _, err := f.pool.Start(ctx, spec("rw-h1-pc", "pc")); !errors.Is(err, noRoute) {
				t.Fatalf("start: %v", err)
			}
			if f.pool.Up("pc") != tc.wantUp {
				t.Fatalf("up = %v, want %v", f.pool.Up("pc"), tc.wantUp)
			}
			if tc.wantUp {
				return
			}
			if _, ok := f.pool.PickNamed("pc", core.Target{Owner: "o"}); ok {
				t.Fatal("an unreachable host was picked again")
			}
			f.ex.handler = nil
			f.pool.StopIdle(ctx, time.Now())
			if vm, ok := f.pool.PickNamed("pc", core.Target{Owner: "o"}); !ok || vm != "pc" {
				t.Fatal("a host that answers again takes jobs")
			}
		})
	}
}

// A shutdown cancels the start; it says nothing about the host.
func TestCancelledStartKeepsHostUp(t *testing.T) {
	f := newHostFixture(t)
	f.setUp("pc", time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "rw-ready") {
			return "rw-ready", "", 0, nil
		}
		cancel()
		return "", "", -1, &connectError{context.Canceled}
	}
	if _, err := f.pool.Start(ctx, spec("rw-h1-pc", "pc")); err == nil {
		t.Fatal("start should fail")
	}
	if !f.pool.Up("pc") {
		t.Fatal("cancelled start marked the host down")
	}
}

func TestSSHConnectFailureIsConnectError(t *testing.T) {
	x := NewSSHExec(SSHConfig{Addr: "127.0.0.1:1", User: "u", Password: "p", DialTimeout: time.Second})
	_, _, _, err := x.Run(context.Background(), "x")
	if ce := (*connectError)(nil); !errors.As(err, &ce) {
		t.Fatalf("%T %v", err, err)
	}
}
