package autocache

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func mk(t *testing.T, p string, age time.Duration, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestEnvForRustupHome(t *testing.T) {
	if got := EnvFor("/c/s", nil)["RUSTUP_HOME"]; got != "/c/s/rustup" {
		t.Fatal(got)
	}
	if _, ok := EnvFor("/c/s", map[string]bool{"RUSTUP_HOME": true})["RUSTUP_HOME"]; ok {
		t.Fatal("a [[cache]] entry for RUSTUP_HOME must win")
	}
}

func TestPruneRustup(t *testing.T) {
	rd := filepath.Join(t.TempDir(), "rustup")
	day := 24 * time.Hour
	mk(t, filepath.Join(rd, ReadyDir, "1.91.1-aaa"), day, "1.91.1")
	mk(t, filepath.Join(rd, ReadyDir, "1.80.0-bbb"), 30*day, "1.80.0")
	mk(t, filepath.Join(rd, "toolchains", "1.91.1-x86_64-unknown-linux-gnu", "bin", "rustc"), 0, "x")
	mk(t, filepath.Join(rd, "toolchains", "1.80.0-x86_64-unknown-linux-gnu", "bin", "rustc"), 0, "x")
	mk(t, filepath.Join(rd, "toolchains", "1.9-x86_64-unknown-linux-gnu", "bin", "rustc"), 0, "x")
	mk(t, filepath.Join(rd, "update-hashes", "1.80.0-x86_64-unknown-linux-gnu"), 0, "h")
	mk(t, filepath.Join(rd, "update-hashes", "1.91.1-x86_64-unknown-linux-gnu"), 0, "h")
	mk(t, filepath.Join(rd, "downloads", "part"), 0, "x")
	mk(t, filepath.Join(rd, "tmp", "part"), 0, "x")

	gone, err := PruneRustup(rd, RustupKeep, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(gone)
	want := []string{"1.80.0-x86_64-unknown-linux-gnu", "1.9-x86_64-unknown-linux-gnu"}
	if !slices.Equal(gone, want) {
		t.Fatalf("removed %v", gone)
	}
	for p, keep := range map[string]bool{
		"toolchains/1.91.1-x86_64-unknown-linux-gnu":    true,
		"update-hashes/1.91.1-x86_64-unknown-linux-gnu": true,
		"update-hashes/1.80.0-x86_64-unknown-linux-gnu": false,
		"downloads/part":         false,
		"tmp/part":               false,
		ReadyDir + "/1.91.1-aaa": true,
		ReadyDir + "/1.80.0-bbb": false,
		"downloads":              true,
	} {
		if exists(filepath.Join(rd, p)) != keep {
			t.Errorf("%s: want exists=%v", p, keep)
		}
	}
}

func TestPruneRustupNeverLeavesTheScope(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	mk(t, filepath.Join(outside, "keepme"), 0, "x")
	rd := filepath.Join(root, "scope", "rustup")
	if err := os.MkdirAll(filepath.Join(rd, "toolchains"), 0o750); err != nil {
		t.Fatal(err)
	}
	// A symlinked scratch dir and toolchain entry point outside.
	if err := os.Symlink(outside, filepath.Join(rd, "downloads")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(rd, "toolchains", "evil")); err != nil {
		t.Fatal(err)
	}
	// A marker naming a path-escaping channel keeps nothing alive.
	mk(t, filepath.Join(rd, ReadyDir, "x"), 0, "../..")
	if _, err := PruneRustup(rd, RustupKeep, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(outside, "keepme")) {
		t.Fatal("followed a symlink out of the scope")
	}
	if exists(filepath.Join(rd, "toolchains", "evil")) {
		t.Fatal("the link itself should go")
	}
	if !safeName("1.2.3") || safeName("../x") || safeName("a/b") || safeName("") {
		t.Fatal("safeName")
	}
}

func TestPruneRustupAllSkipsBusyScopes(t *testing.T) {
	base := t.TempDir()
	for _, s := range []string{"org__busy", "org__idle"} {
		mk(t, filepath.Join(base, s, "rustup", "toolchains", "1.80.0-x", "bin", "rustc"), 0, "x")
	}
	gone, err := PruneRustupAll(base, map[string]bool{"org/busy": true}, RustupKeep, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gone["org/idle"]; !ok || len(gone) != 1 {
		t.Fatalf("%v", gone)
	}
	if !exists(filepath.Join(base, "org__busy", "rustup", "toolchains", "1.80.0-x")) {
		t.Fatal("a busy scope must be left alone")
	}
}

func TestHasToolchain(t *testing.T) {
	rd := t.TempDir()
	mk(t, filepath.Join(rd, "toolchains", "1.91.1-x86_64-unknown-linux-gnu", "f"), 0, "x")
	if !HasToolchain(rd, "1.91.1") || HasToolchain(rd, "1.91") || HasToolchain(rd, "stable") {
		t.Fatal("prefix match must stop at the channel boundary")
	}
}
