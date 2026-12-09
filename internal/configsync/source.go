// Package configsync keeps an instance's config.toml in step with a file in
// a GitHub repo: it checks the file on a schedule, validates a new version
// before it touches the live one, keeps the last good config, and rolls
// back a version the service cannot start with.
//
// The link itself (which repo, file and branch) lives in a small host-local
// file beside the config, config-source.toml, so the synced config never
// has to describe where it comes from, and "I don't want to use GitHub" is
// just that file not existing.
package configsync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/orimovo/runner-warden/internal/config"
)

// DefaultInterval is how often the source is checked when the link names
// no interval; MinInterval is the shortest allowed.
const (
	DefaultInterval = 5 * time.Minute
	MinInterval     = time.Minute
)

// Source is where an instance's config comes from.
type Source struct {
	// Repo is owner/name.
	Repo string `toml:"repo"`
	// Path is the config file's path in the repo.
	Path string `toml:"path"`
	// Ref is the branch, tag or commit to follow; "" is the repo's default
	// branch at the time of linking (written out, so it never changes
	// under you).
	Ref string `toml:"ref"`
	// Interval is how often to check (default 5m, at least 1m).
	Interval config.Duration `toml:"interval,omitempty"`
	// TokenFile is a token that can read Repo; default github.token_file.
	// A fine-grained token with only Contents: read on that one repo is
	// the narrowest choice.
	TokenFile string `toml:"token_file,omitempty"`
}

var (
	repoRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	refRe  = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]{0,199}$`)
)

// Owner and Name split Repo.
func (s Source) Owner() string { o, _, _ := strings.Cut(s.Repo, "/"); return o }

// Name is the repo name without its owner.
func (s Source) Name() string { _, n, _ := strings.Cut(s.Repo, "/"); return n }

// Every is the check interval with its default.
func (s Source) Every() time.Duration {
	if s.Interval == 0 {
		return DefaultInterval
	}
	return s.Interval.D()
}

// String is repo/path@ref, for logs.
func (s Source) String() string { return s.Repo + "/" + s.Path + "@" + s.Ref }

// Validate checks the link's shape. Ref must be set: Link fills it in.
func (s Source) Validate() error {
	switch {
	case !repoRe.MatchString(s.Repo):
		return fmt.Errorf("repo %q: want owner/name", s.Repo)
	case s.Path == "" || strings.HasPrefix(s.Path, "/") || path.Clean(s.Path) != s.Path || strings.HasPrefix(s.Path, "../") || s.Path == "..":
		return fmt.Errorf("path %q: want a file path inside the repo, such as ci/config.toml", s.Path)
	case !strings.HasSuffix(s.Path, ".toml"):
		return fmt.Errorf("path %q: the config is a .toml file", s.Path)
	case !refRe.MatchString(s.Ref) || strings.Contains(s.Ref, ".."):
		return fmt.Errorf("ref %q: want a branch, tag or commit", s.Ref)
	case s.Interval != 0 && s.Interval.D() < MinInterval:
		return fmt.Errorf("interval %s: at least %s", s.Interval.D(), MinInterval)
	case s.TokenFile != "" && !filepath.IsAbs(s.TokenFile):
		return fmt.Errorf("token_file %q: want an absolute path", s.TokenFile)
	}
	return nil
}

// configPath is the live config of an instance; tests point it elsewhere.
var configPath = config.Path

// Paths of the files this package keeps beside an instance's config.
func dir(instance string) string { return filepath.Dir(configPath(instance)) }

// SourcePath is the link file.
func SourcePath(instance string) string { return filepath.Join(dir(instance), "config-source.toml") }

// StatePath is what the last check found, and any version waiting to prove
// it starts.
func StatePath(instance string) string { return filepath.Join(dir(instance), "config-sync.json") }

// LastGoodPath is the config the service last ran with before a synced
// version replaced it.
func LastGoodPath(instance string) string { return configPath(instance) + ".last-good" }

// LoadSource reads the link; nil with no error when there is none.
func LoadSource(instance string) (*Source, error) {
	var s Source
	md, err := toml.DecodeFile(SourcePath(instance), &s)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", SourcePath(instance), err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("%s: unknown keys: %v", SourcePath(instance), und)
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", SourcePath(instance), err)
	}
	return &s, nil
}

// SaveSource writes the link.
func SaveSource(instance string, s Source) error {
	if err := s.Validate(); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Where this instance's config.toml comes from. runner-warden checks it\n" +
		"# on a schedule and applies new versions; see `runner-warden config source`.\n" +
		"# Delete this file (or run `runner-warden config source --off`) to manage\n" +
		"# config.toml by hand again.\n")
	if err := toml.NewEncoder(&b).Encode(s); err != nil {
		return err
	}
	return writeAtomic(SourcePath(instance), []byte(b.String()), 0o640, -1)
}

// RemoveSource deletes the link; no link is not an error.
func RemoveSource(instance string) error {
	if err := os.Remove(SourcePath(instance)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// writeAtomic replaces file through a temp file in the same directory. gid
// >= 0 sets the group (the config is group-readable by the service group).
func writeAtomic(file string, data []byte, mode fs.FileMode, gid int) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck // gone after the rename
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if gid >= 0 {
		_ = os.Chown(tmp, -1, gid) // best effort: only root may change it
	}
	return os.Rename(tmp, file)
}

// Install writes a config fetched from src at commit as the instance's
// config.toml, links the instance to src and records it as in sync. Setup
// uses it on a host that has no config yet.
func Install(instance string, data []byte, src Source, commit string) error {
	if err := src.Validate(); err != nil {
		return err
	}
	if err := writeAtomic(configPath(instance), data, 0o640, -1); err != nil {
		return err
	}
	if err := SaveSource(instance, src); err != nil {
		return err
	}
	return SaveStatus(instance, Status{
		Result: ResultInSync, Repo: src.Repo, Path: src.Path, Ref: src.Ref, Interval: src.Every().String(),
		Commit: commit, AppliedAt: time.Now(), CheckedAt: time.Now(),
	})
}
