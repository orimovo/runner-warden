package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func rustReq(t *testing.T, image string) RustInstall {
	t.Helper()
	r, err := ParseRust([]byte("[toolchain]\nchannel = \"1.91.1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	return RustInstall{Dir: t.TempDir(), Image: image, Args: r.InstallArgs(), Key: r.Key(), Channel: r.Channel}
}

// installs fakes rustup: it creates the toolchain dir the way rustup would.
func installs(n *atomic.Int32, exit int) RunFunc {
	return func(_ context.Context, o OneShot) (int, error) {
		n.Add(1)
		time.Sleep(20 * time.Millisecond)
		if exit == 0 {
			_ = os.MkdirAll(filepath.Join(o.Env["RUSTUP_HOME"], "toolchains", "1.91.1-x86_64-unknown-linux-gnu"), 0o750)
		}
		return exit, nil
	}
}

func TestEnsureRustInstallsOnceThenHits(t *testing.T) {
	var n atomic.Int32
	r := rustReq(t, "img:1")
	var wg sync.WaitGroup
	outs := make([]Outcome, 4)
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := EnsureRust(context.Background(), installs(&n, 0), r)
			if err != nil {
				t.Error(err)
			}
			outs[i] = o
		}()
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("want one install for concurrent grants, got %d", n.Load())
	}
	installed := 0
	for _, o := range outs {
		if o == Installed {
			installed++
		}
	}
	if installed != 1 {
		t.Fatalf("outcomes %v", outs)
	}
	if o, err := EnsureRust(context.Background(), installs(&n, 0), r); err != nil || o != Cached || n.Load() != 1 {
		t.Fatalf("warm job: %v %v calls=%d", o, err, n.Load())
	}
}

func TestEnsureRustMarkerHitStartsNoContainer(t *testing.T) {
	var n atomic.Int32
	r := rustReq(t, "img:2")
	rd := filepath.Join(r.Dir, "rustup")
	_ = os.MkdirAll(filepath.Join(rd, "toolchains", "1.91.1-x"), 0o750)
	_ = os.MkdirAll(filepath.Join(rd, ".rw-ready"), 0o750)
	marker := filepath.Join(rd, ".rw-ready", r.Key)
	_ = os.WriteFile(marker, []byte(r.Channel), 0o600)
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(marker, old, old)
	if o, err := EnsureRust(context.Background(), installs(&n, 0), r); err != nil || o != Cached || n.Load() != 0 {
		t.Fatalf("%v %v %d", o, err, n.Load())
	}
	if st, _ := os.Stat(marker); time.Since(st.ModTime()) > time.Hour {
		t.Fatal("a hit must touch the marker")
	}
}

func TestEnsureRustMarkerWithoutToolchainReinstalls(t *testing.T) {
	var n atomic.Int32
	r := rustReq(t, "img:3")
	rd := filepath.Join(r.Dir, "rustup")
	_ = os.MkdirAll(filepath.Join(rd, ".rw-ready"), 0o750)
	_ = os.WriteFile(filepath.Join(rd, ".rw-ready", r.Key), []byte(r.Channel), 0o600)
	if o, err := EnsureRust(context.Background(), installs(&n, 0), r); err != nil || o != Installed || n.Load() != 1 {
		t.Fatalf("%v %v %d", o, err, n.Load())
	}
}

func TestEnsureRustFailuresWriteNoMarker(t *testing.T) {
	var n atomic.Int32
	r := rustReq(t, "img:4")
	if _, err := EnsureRust(context.Background(), installs(&n, 1), r); err == nil {
		t.Fatal("a failed install must be an error")
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "rustup", ".rw-ready", r.Key)); err == nil {
		t.Fatal("no marker after a failure")
	}
	boom := func(context.Context, OneShot) (int, error) { return -1, errors.New("docker down") }
	if _, err := EnsureRust(context.Background(), boom, r); err == nil {
		t.Fatal("runner error")
	}
}

func TestEnsureRustNoRustupInImageIsRemembered(t *testing.T) {
	var n atomic.Int32
	r := rustReq(t, "img:norustup")
	for range 3 {
		if o, err := EnsureRust(context.Background(), installs(&n, 127), r); err != nil || o != NoRustup {
			t.Fatalf("%v %v", o, err)
		}
	}
	if n.Load() != 1 {
		t.Fatalf("an image without rustup is tried once, got %d", n.Load())
	}
}

func TestEnsureRustRunsArgvWithoutShell(t *testing.T) {
	r := rustReq(t, "img:5")
	var got OneShot
	_, _ = EnsureRust(context.Background(), func(_ context.Context, o OneShot) (int, error) { got = o; return 0, nil }, r)
	if got.Cmd[0] != "rustup" || got.Dir != r.Dir || got.Env["RUSTUP_HOME"] != filepath.Join(r.Dir, "rustup") {
		t.Fatalf("%+v", got)
	}
	for _, a := range got.Cmd {
		if a == "sh" || a == "-c" {
			t.Fatalf("no shell: %v", got.Cmd)
		}
	}
}
