package toolchain

import (
	"context"
	"testing"
)

func TestMachinesLockGivesUpWithContext(t *testing.T) {
	var m Machines
	unlock, err := m.Lock(context.Background(), "pc")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Ensure(ctx, "pc", "k", func(context.Context) (Outcome, error) { return Installed, nil }); err == nil {
		t.Fatal("a waiter must give up with its context")
	}
	unlock()
}
