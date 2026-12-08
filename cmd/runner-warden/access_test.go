//go:build unix

package main

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestSocketGroupNeedsGroupAccess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	fi, _ := os.Stat(p)
	if g, member := socketGroup(fi, me); g != "" || member {
		t.Fatalf("a 0600 socket has no usable group: %q %v", g, member)
	}
}

func TestEnsureAccessLeavesAMissingSocketToTheCall(t *testing.T) {
	if err := ensureAccess(filepath.Join(t.TempDir(), "none.sock")); err != nil {
		t.Fatal(err)
	}
}
