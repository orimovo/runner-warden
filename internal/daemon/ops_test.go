package daemon

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/hookapi"
)

func TestOpsDrainWaitsForRunningOps(t *testing.T) {
	var o ops
	end1, err := o.begin("cleanup")
	if err != nil {
		t.Fatal(err)
	}
	end2, _ := o.begin("mac cleanup")
	names, idle := o.drain()
	if len(names) != 2 || idle == nil {
		t.Fatalf("drain: %v %v", names, idle)
	}
	if _, err := o.begin("cleanup"); !errors.Is(err, errRestarting) {
		t.Fatalf("a new op while draining: %v", err)
	}
	end1()
	end1() // ending twice is harmless
	select {
	case <-idle:
		t.Fatal("idle with an op still running")
	default:
	}
	end2()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("not idle after the last op ended")
	}
	o.resume()
	if _, err := o.begin("cleanup"); err != nil {
		t.Fatalf("after resume: %v", err)
	}
}

func TestOpsDrainWithNothingRunning(t *testing.T) {
	var o ops
	if names, idle := o.drain(); names != nil || idle != nil {
		t.Fatalf("drain: %v %v", names, idle)
	}
}

// A restart waits for a running cleanup, and gives up after its bound.
func TestWaitOps(t *testing.T) {
	d := &Daemon{log: slog.New(slog.DiscardHandler)}
	end, _ := d.ops.begin("cleanup")
	done := make(chan struct{})
	go func() { d.waitOps(context.Background(), "config abc", time.Minute); close(done) }()
	select {
	case <-done:
		t.Fatal("restart did not wait for the cleanup")
	case <-time.After(50 * time.Millisecond):
	}
	end()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("restart still waiting after the cleanup ended")
	}

	d = &Daemon{log: slog.New(slog.DiscardHandler)}
	if _, err := d.ops.begin("cleanup"); err != nil { // never ends
		t.Fatal(err)
	}
	start := time.Now()
	d.waitOps(context.Background(), "config abc", 20*time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatal("restart waited past its bound")
	}
}

// A quiesce waits for a running cleanup, then refuses new cleanups for a
// while.
func TestQuiesceWaitsThenRefuses(t *testing.T) {
	d := &Daemon{log: slog.New(slog.DiscardHandler)}
	end, _ := d.ops.begin("cleanup")
	got := make(chan hookapi.QuiesceResponse, 1)
	go func() {
		got <- d.quiesce(context.Background(), hookapi.QuiesceRequest{Reason: "update", WaitSeconds: 5})
	}()
	time.Sleep(50 * time.Millisecond)
	end()
	select {
	case r := <-got:
		if r.TimedOut || len(r.Operations) != 1 || r.Operations[0] != "cleanup" {
			t.Fatalf("quiesce: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quiesce did not return after the cleanup ended")
	}
	if _, err := d.ops.begin("cleanup"); !errors.Is(err, errRestarting) {
		t.Fatalf("a cleanup right after quiesce: %v", err)
	}
	if r := d.cleanup(context.Background(), hookapi.CleanupRequest{Items: []string{"h/x"}}); r.Error == "" {
		t.Fatal("cleanup during quiesce was not refused")
	}
}

// Long Windows setup runs are tracked: a restart waits for one, and none
// starts while a restart waits.
func TestTrackedWaitsForRestart(t *testing.T) {
	d := &Daemon{}
	ran := false
	if !d.tracked("windows packages", func() {
		names, idle := d.ops.drain()
		if len(names) != 1 || names[0] != "windows packages" || idle == nil {
			t.Errorf("running op not seen by a restart: %v", names)
		}
		d.ops.resume()
		ran = true
	}) || !ran {
		t.Fatal("ran")
	}
	d.ops.drain()
	if d.tracked("windows host setup", func() { t.Error("must not start while a restart waits") }) {
		t.Fatal("refused while draining")
	}
	d.ops.resume()
}
