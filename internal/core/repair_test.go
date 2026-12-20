package core

import (
	"errors"
	"testing"
)

func TestOpGuardBegin(t *testing.T) {
	var none OpGuard
	if end, ok := none.Begin("x"); !ok || end == nil {
		t.Fatal("a nil guard tracks nothing and allows")
	}
	ended := false
	g := OpGuard(func(string) (func(), error) { return func() { ended = true }, nil })
	end, ok := g.Begin("x")
	if !ok {
		t.Fatal("allowed")
	}
	end()
	if !ended {
		t.Fatal("end reaches the guard")
	}
	refuse := OpGuard(func(string) (func(), error) { return nil, errors.New("restarting") })
	if _, ok := refuse.Begin("x"); ok {
		t.Fatal("refused while a restart waits")
	}
}
