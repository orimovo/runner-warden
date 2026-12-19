package tartvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// rustGuest runs the scripts for real under sh with a fake rustup on PATH.
type rustGuest struct {
	shGuest
	calls int
}

func (g *rustGuest) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	g.calls++
	return g.shGuest.Command(ctx, cmd, stdin)
}

// newRustHost's fake rustup logs each argument on its own line and creates
// the toolchain dir; it fails when $HOME/fail exists.
func newRustHost(t *testing.T) (*Host, *rustGuest, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	fake := `#!/bin/sh
[ "$1" = default ] && { echo "stable-aarch64-apple-darwin (default)"; exit 0; }
[ -f "$HOME/fail" ] && exit 1
printf '%s\n' "$@" >> "$HOME/args"
mkdir -p "$HOME/.rustup/toolchains/$3-aarch64-apple-darwin"
`
	if err := os.WriteFile(filepath.Join(bin, "rustup"), []byte(fake), 0o700); err != nil { //nolint:gosec // the fake must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	g := &rustGuest{shGuest: shGuest{home}}
	h := New(Config{Name: "mac", VM: "vm1", Tart: "tart", Instance: "main", Cmd: g, Now: time.Now})
	return h, g, home
}

func macPin(channel string, extra ...string) *core.RustPin {
	return &core.RustPin{Channel: channel, Key: channel + "-k", Args: append([]string{"toolchain", "install", channel}, extra...)}
}

func TestRustInstallsOnceAndQuotes(t *testing.T) {
	h, g, home := newRustHost(t)
	ctx := context.Background()
	odd := `a 'b' $(touch pwned) ;c`
	h.ensureRust(ctx, macPin("1.91.1", odd))
	h.ensureRust(ctx, macPin("1.91.1", odd))
	if g.calls != 1 {
		t.Fatalf("a marker hit must make no SSH call: %d", g.calls)
	}
	b, err := os.ReadFile(filepath.Join(home, "args")) //nolint:gosec // a test temp file
	if err != nil || !strings.HasSuffix(string(b), "1.91.1\n"+odd+"\n") {
		t.Fatalf("%q %v", b, err)
	}
	// A daemon restart: the guest's marker answers, rustup is not run again.
	h.rust.Forget("mac")
	h.ensureRust(ctx, macPin("1.91.1", odd))
	if b2, _ := os.ReadFile(filepath.Join(home, "args")); len(b2) != len(b) { //nolint:gosec // a test temp file
		t.Fatal("installed twice")
	}
}

func TestRustFailureIsNotRemembered(t *testing.T) {
	h, g, home := newRustHost(t)
	if err := os.WriteFile(filepath.Join(home, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.ensureRust(context.Background(), macPin("1.91.1"))
	h.ensureRust(context.Background(), macPin("1.91.1"))
	if g.calls != 2 {
		t.Fatalf("calls %d", g.calls)
	}
}

func TestPruneRustRemovesOnlyOurUnusedToolchains(t *testing.T) {
	h, _, home := newRustHost(t)
	ctx := context.Background()
	tc := func(c string) string { return filepath.Join(home, ".rustup", "toolchains", c+"-aarch64-apple-darwin") }
	// Already there before any job pinned it: the user's own.
	if err := os.MkdirAll(tc("1.80.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"1.80.0", "1.90.0", "1.91.1", "stable"} {
		h.ensureRust(ctx, macPin(c))
	}
	// Added by hand later, for another triple: not ours either.
	manual := filepath.Join(home, ".rustup", "toolchains", "1.90.0-x86_64-apple-darwin")
	if err := os.MkdirAll(manual, 0o750); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * 24 * time.Hour)
	for _, c := range []string{"1.80.0", "1.90.0", "stable"} {
		if err := os.Chtimes(filepath.Join(home, ".rustup", ".rw-ready", c+"-k"), old, old); err != nil {
			t.Fatal(err)
		}
	}
	scratch := filepath.Join(home, ".rustup", "downloads", "part")
	if err := os.MkdirAll(scratch, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scratch, old, old); err != nil {
		t.Fatal(err)
	}
	h.pruneRust(ctx)
	for path, kept := range map[string]bool{tc("1.80.0"): true, tc("1.90.0"): false, tc("1.91.1"): true, tc("stable"): true, manual: true, scratch: false} {
		if _, err := os.Stat(path); (err == nil) != kept {
			t.Errorf("%s: kept=%v want %v", filepath.Base(path), err == nil, kept)
		}
	}
}
