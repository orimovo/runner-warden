package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
)

// InstallTimeout bounds one pre-install container.
const InstallTimeout = 10 * time.Minute

// noRustupFor is how long an image without rustup is left alone.
const noRustupFor = time.Hour

// RustInstall asks a machine to install a toolchain into a scope's
// RUSTUP_HOME before a job. It travels to remote hosts as JSON.
type RustInstall struct {
	Dir      string   `json:"dir"`   // the scope's cache dir, on that machine
	Image    string   `json:"image"` // the runner's image; "" = the backend default
	UID      int      `json:"uid"`
	Args     []string `json:"args"`    // rustup's arguments (Rust.InstallArgs)
	Key      string   `json:"key"`     // marker name (Rust.Key)
	Channel  string   `json:"channel"` // marker content
	MemBytes int64    `json:"mem_bytes,omitempty"`
	CPUSet   string   `json:"cpuset,omitempty"`
}

// OneShot is a short-lived container: Cmd run as UID with only Dir mounted
// at the same path.
type OneShot struct {
	Image    string
	UID      int
	Dir      string
	Env      map[string]string
	Cmd      []string
	MemBytes int64
	CPUSet   string
}

// RunFunc runs a OneShot and returns its exit code. A command that cannot
// start because it is missing in the image returns 127.
type RunFunc func(ctx context.Context, o OneShot) (exit int, err error)

// Outcome says what EnsureRust did.
type Outcome string

// Outcomes of EnsureRust.
const (
	Cached    Outcome = "cached"    // already installed
	Installed Outcome = "installed" // installed now
	NoRustup  Outcome = "no-rustup" // the image has no rustup
)

var noRustup sync.Map // image -> time.Time

// EnsureRust makes sure the toolchain is in the scope's RUSTUP_HOME. A marker
// hit costs no container. Installs for one scope are serialised, and the
// marker is re-checked under the lock, so jobs arriving together install
// once. An error means the job should simply run (and install it itself).
func EnsureRust(ctx context.Context, run RunFunc, r RustInstall) (Outcome, error) {
	rd := filepath.Join(r.Dir, autocache.RustupDir)
	marker := filepath.Join(rd, autocache.ReadyDir, r.Key)
	if ready(rd, marker, r.Channel) {
		return Cached, nil
	}
	if t, ok := noRustup.Load(r.Image); ok && time.Since(t.(time.Time)) < noRustupFor {
		return NoRustup, nil
	}
	if err := mkdirFor(filepath.Join(rd, autocache.ReadyDir), r.Dir, r.UID); err != nil {
		return "", err
	}
	unlock, err := autocache.LockRustup(rd)
	if err != nil {
		return "", err
	}
	defer unlock()
	if ready(rd, marker, r.Channel) {
		return Cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	exit, err := run(ctx, OneShot{
		Image: r.Image, UID: r.UID, Dir: r.Dir,
		Env:      map[string]string{"RUSTUP_HOME": rd},
		Cmd:      append([]string{"rustup"}, r.Args...),
		MemBytes: r.MemBytes, CPUSet: r.CPUSet,
	})
	switch {
	case err != nil:
		return "", err
	case exit == 127:
		noRustup.Store(r.Image, time.Now())
		return NoRustup, nil
	case exit != 0:
		return "", errors.New("rustup install failed")
	}
	if err := os.WriteFile(marker, []byte(r.Channel), 0o644); err != nil { //nolint:gosec // a marker
		return "", err
	}
	return Installed, nil
}

// ready touches the marker (its mtime is the last use) and reports whether
// the toolchain it vouches for is still there.
func ready(rd, marker, channel string) bool {
	if _, err := os.Lstat(marker); err != nil {
		return false
	}
	if !autocache.HasToolchain(rd, channel) {
		return false
	}
	now := time.Now()
	_ = os.Chtimes(marker, now, now)
	return true
}

// mkdirFor makes dir and its parents up to scopeDir usable by the runner uid.
func mkdirFor(dir, scopeDir string, uid int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the runner user must reach it
		return err
	}
	if os.Geteuid() == 0 {
		for p := dir; p != scopeDir && len(p) > len(scopeDir); p = filepath.Dir(p) {
			_ = os.Chown(p, uid, uid)
		}
	}
	return nil
}
