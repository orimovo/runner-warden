// Package toolchain reads the toolchain a repo pins for itself, so the host
// can install it once into a cache instead of every job downloading it.
//
// Rust: the repo's own rust-toolchain.toml (or legacy rust-toolchain) is the
// one source of truth. rustup honours it inside the job; runner-warden only
// pre-installs the same toolchain, serialised, because parallel jobs that
// install into one shared RUSTUP_HOME collide ("could not rename
// 'downloaded' file").
//
// The file is untrusted repo content: every value ends up as an argument to
// rustup on the host, so each one is checked against a strict pattern and
// never passed through a shell.
package toolchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// RustPaths are where a repo pins its Rust toolchain, in rustup's order.
var RustPaths = []string{"rust-toolchain.toml", "rust-toolchain"}

const (
	maxFileSize = 4 << 10
	maxList     = 16
)

var (
	// stable, beta, nightly, 1.91, 1.91.1, nightly-2026-01-02, beta-2026-01-02.
	// Custom toolchain names, paths and host triples in the channel are
	// refused: a host cache only holds what rustup can download.
	channelRe = regexp.MustCompile(`^(stable|beta|nightly|[0-9]{1,3}\.[0-9]{1,3}(\.[0-9]{1,3})?)(-[0-9]{4}-[0-9]{2}-[0-9]{2})?$`)
	// rustfmt, clippy, rust-src, llvm-tools-preview, rustc-codegen-cranelift-preview.
	componentRe = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	// x86_64-unknown-linux-musl, wasm32-unknown-unknown, thumbv7em-none-eabihf.
	targetRe = regexp.MustCompile(`^[a-z0-9_]+(-[a-z0-9_.]+){1,4}$`)
	profiles = []string{"minimal", "default", "complete"}
)

// Rust is a validated rust-toolchain.toml.
type Rust struct {
	Channel    string
	Profile    string // "" = rustup's default
	Components []string
	Targets    []string
}

// ParseRust parses rust-toolchain.toml, or the legacy rust-toolchain file
// (TOML, or a bare channel name). A file with no channel (path only, or
// empty) returns nil, nil: nothing for the host to install.
func ParseRust(b []byte) (*Rust, error) {
	if len(b) > maxFileSize {
		return nil, errors.New("rust-toolchain: file too large")
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return nil, nil
	}
	// Legacy one-line form: just the channel.
	if !bytes.ContainsAny(trimmed, "[=\n") {
		r := &Rust{Channel: string(trimmed)}
		return r, r.validate()
	}
	var f struct {
		Toolchain struct {
			Channel    string   `toml:"channel"`
			Path       string   `toml:"path"`
			Profile    string   `toml:"profile"`
			Components []string `toml:"components"`
			Targets    []string `toml:"targets"`
		} `toml:"toolchain"`
	}
	if _, err := toml.Decode(string(b), &f); err != nil {
		return nil, fmt.Errorf("rust-toolchain: %w", err)
	}
	t := f.Toolchain
	if t.Channel == "" {
		return nil, nil
	}
	r := &Rust{Channel: t.Channel, Profile: t.Profile, Components: t.Components, Targets: t.Targets}
	if err := r.validate(); err != nil {
		return nil, err
	}
	// Stable order and no repeats, so Key does not change with formatting.
	slices.Sort(r.Components)
	r.Components = slices.Compact(r.Components)
	slices.Sort(r.Targets)
	r.Targets = slices.Compact(r.Targets)
	return r, nil
}

func (r *Rust) validate() error {
	if !channelRe.MatchString(r.Channel) {
		return fmt.Errorf("rust-toolchain: channel %q: want stable, beta, nightly or a version, optionally -YYYY-MM-DD", r.Channel)
	}
	if r.Profile != "" && !slices.Contains(profiles, r.Profile) {
		return fmt.Errorf("rust-toolchain: profile %q: want minimal, default or complete", r.Profile)
	}
	if len(r.Components) > maxList || len(r.Targets) > maxList {
		return fmt.Errorf("rust-toolchain: at most %d components and %d targets", maxList, maxList)
	}
	for _, c := range r.Components {
		if len(c) > 64 || !componentRe.MatchString(c) {
			return fmt.Errorf("rust-toolchain: component %q: not a component name", c)
		}
	}
	for _, t := range r.Targets {
		if len(t) > 64 || !targetRe.MatchString(t) {
			return fmt.Errorf("rust-toolchain: target %q: not a target triple", t)
		}
	}
	return nil
}

// InstallArgs are rustup's arguments (no shell) to install the toolchain.
// --no-self-update keeps a job's rustup from replacing itself.
func (r *Rust) InstallArgs() []string {
	a := []string{"toolchain", "install", r.Channel, "--no-self-update"}
	if r.Profile != "" {
		a = append(a, "--profile", r.Profile)
	}
	for _, c := range r.Components {
		a = append(a, "--component", c)
	}
	for _, t := range r.Targets {
		a = append(a, "--target", t)
	}
	return a
}

// Key names this exact install (channel, profile, components, targets): a
// marker under this name means it is done.
func (r *Rust) Key() string {
	s := strings.Join([]string{r.Channel, r.Profile, strings.Join(r.Components, ","), strings.Join(r.Targets, ",")}, "|")
	h := sha256.Sum256([]byte(s))
	return r.Channel + "-" + hex.EncodeToString(h[:6])
}
