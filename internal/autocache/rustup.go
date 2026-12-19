package autocache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// RustupDir is the scope's RUSTUP_HOME.
	RustupDir = "rustup"
	// ReadyDir holds one marker per finished toolchain install; its mtime is
	// the last use, its content the channel.
	ReadyDir = ".rw-ready"
	// LockFile serialises installs and pruning in a scope's RUSTUP_HOME.
	LockFile = ".rw-lock"
)

// RustupKeep is how long a toolchain stays after it was last asked for.
const RustupKeep = 14 * 24 * time.Hour

// safeName reports whether n is one plain path element.
func safeName(n string) bool {
	return n != "" && n != "." && !strings.Contains(n, "..") && !strings.ContainsAny(n, `/\\`)
}

// isToolchainOf reports whether a toolchains/ entry belongs to channel:
// "1.91.1-x86_64-unknown-linux-gnu" belongs to "1.91.1".
func isToolchainOf(name, channel string) bool {
	return name == channel || strings.HasPrefix(name, channel+"-")
}

// HasToolchain reports whether rustupDir's toolchains hold one for channel.
func HasToolchain(rustupDir, channel string) bool {
	ents, err := os.ReadDir(filepath.Join(rustupDir, "toolchains"))
	if err != nil {
		return false
	}
	for _, e := range ents {
		if e.IsDir() && isToolchainOf(e.Name(), channel) {
			return true
		}
	}
	return false
}

// PruneRustup trims one scope's RUSTUP_HOME (rustupDir): it empties downloads
// and tmp, drops markers not touched within keep, and removes each toolchain
// (and its update hash) that no remaining marker's channel names. It never
// follows a symlink out of rustupDir and returns the toolchains it removed.
// The caller holds the scope's lock and knows no job is using it.
func PruneRustup(rustupDir string, keep time.Duration, now time.Time) ([]string, error) {
	if st, err := os.Lstat(rustupDir); err != nil || !st.IsDir() {
		return nil, nil // nothing to do, or not a plain dir
	}
	var errs []error
	for _, d := range []string{"downloads", "tmp"} {
		errs = append(errs, emptyDir(filepath.Join(rustupDir, d)))
	}
	var channels []string
	ready := filepath.Join(rustupDir, ReadyDir)
	if ents, err := os.ReadDir(ready); err == nil {
		for _, e := range ents {
			if !safeName(e.Name()) {
				continue
			}
			p := filepath.Join(ready, e.Name())
			st, err := os.Lstat(p)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			if now.Sub(st.ModTime()) > keep {
				errs = append(errs, os.Remove(p))
				continue
			}
			b, err := os.ReadFile(p) //nolint:gosec // p is a checked marker name
			if c := strings.TrimSpace(string(b)); err == nil && safeName(c) {
				channels = append(channels, c)
			}
		}
	}
	var removed []string
	tc := filepath.Join(rustupDir, "toolchains")
	if st, err := os.Lstat(tc); err == nil && st.IsDir() {
		ents, _ := os.ReadDir(tc)
		for _, e := range ents {
			n := e.Name()
			if !safeName(n) || usedBy(n, channels) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(tc, n)); err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, removeIfExists(filepath.Join(rustupDir, "update-hashes", n)))
			removed = append(removed, n)
		}
	}
	return removed, errors.Join(errs...)
}

func usedBy(name string, channels []string) bool {
	for _, c := range channels {
		if isToolchainOf(name, c) {
			return true
		}
	}
	return false
}

func removeIfExists(p string) error {
	if err := os.RemoveAll(p); err != nil {
		return err
	}
	return nil
}

// emptyDir removes what is in dir (not dir itself); a symlink is removed as
// a link, never followed.
func emptyDir(dir string) error {
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		if safeName(e.Name()) {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// PruneRustupAll prunes every scope under base not in busy, under each
// scope's rustup lock, and returns the toolchains removed per scope.
func PruneRustupAll(base string, busy map[string]bool, keep time.Duration, now time.Time) (map[string][]string, error) {
	ents, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var errs []error
	for _, e := range ents {
		scope := strings.ReplaceAll(e.Name(), "__", "/")
		if !e.IsDir() || busy[scope] {
			continue
		}
		rd := filepath.Join(base, e.Name(), RustupDir)
		if _, err := os.Lstat(rd); err != nil {
			continue
		}
		unlock, err := LockRustup(rd)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		gone, err := PruneRustup(rd, keep, now)
		unlock()
		errs = append(errs, err)
		if len(gone) > 0 {
			out[scope] = gone
		}
	}
	return out, errors.Join(errs...)
}
