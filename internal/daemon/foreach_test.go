package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestForEachLimitRunsEveryItemWithinTheLimit(t *testing.T) {
	var running, peak, done atomic.Int32
	items := make([]int, 20)
	err := forEachLimit(context.Background(), items, 4, func(context.Context, int) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if done.Load() != 20 {
		t.Fatalf("ran %d of 20", done.Load())
	}
	if peak.Load() > 4 || peak.Load() < 2 {
		t.Fatalf("peak concurrency %d, want 2..4", peak.Load())
	}
}

func TestForEachLimitReturnsTheFailureNotTheCancellations(t *testing.T) {
	boom := errors.New("boom")
	var after atomic.Int32
	err := forEachLimit(context.Background(), []int{0, 1, 2, 3, 4, 5, 6, 7}, 2, func(ctx context.Context, i int) error {
		if i == 3 {
			return boom
		}
		if i > 3 {
			after.Add(1)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
			return nil
		}
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if after.Load() > 2 {
		t.Fatalf("%d items after the failure still ran", after.Load())
	}
}
