// Package registryauth keeps the sign-ins runner-warden uses to pull private
// runner images: one username and password (or token) per registry host, in a
// root-only file beside the instance's config.
package registryauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/registry"
)

// FileName is the store's file name inside an instance's config dir.
const FileName = "registries.json"

// hubKey is how the Docker daemon names Docker Hub in a build's auth configs.
const hubKey = "https://index.docker.io/v1/"

// Entry is one registry's sign-in.
type Entry struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Store maps a registry host (see NormalizeHost) to its sign-in.
type Store map[string]Entry

// NormalizeHost reduces what people type for a registry to its host: no
// scheme, path or trailing slash, lower case, and Docker Hub's several names
// as "docker.io".
func NormalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	switch h {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com", "hub.docker.com":
		return "docker.io"
	}
	return h
}

// HostOf is the registry an image reference is pulled from ("ubuntu" is
// Docker Hub's); "" when ref is not an image reference.
func HostOf(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ""
	}
	return NormalizeHost(reference.Domain(named))
}

// Load reads the store at path. A missing file is an empty store.
func Load(path string) (Store, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the instance's own sign-in file
	if errors.Is(err, fs.ErrNotExist) {
		return Store{}, nil
	}
	if err != nil {
		return nil, err
	}
	s := Store{}
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Save writes the store to path, readable by its owner only, replacing the
// old file in one step.
func (s Store) Save(path string) error {
	b, err := json.MarshalIndent(s, "", "  ") //nolint:gosec // storing the password is this file's purpose; it is written 0600
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".registries-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Hosts lists the registries with a sign-in, sorted.
func (s Store) Hosts() []string {
	out := make([]string, 0, len(s))
	for h := range s {
		out = append(out, h)
	}
	slices.Sort(out)
	return out
}

// GHCR is GitHub's container registry.
const GHCR = "ghcr.io"

// WithGitHubToken returns the store with token as the ghcr.io sign-in when
// it has none of its own: a stored sign-in always wins.
func (s Store) WithGitHubToken(token string) Store {
	if token == "" {
		return s
	}
	if _, ok := s[GHCR]; ok {
		return s
	}
	out := make(Store, len(s)+1)
	for h, e := range s {
		out[h] = e
	}
	out[GHCR] = Entry{Username: "token", Password: token} // ghcr.io reads only the token
	return out
}

func (e Entry) config(host string) registry.AuthConfig {
	return registry.AuthConfig{Username: e.Username, Password: e.Password, ServerAddress: host}
}

// PullAuth is the value the Docker API takes as a pull's registry auth for
// ref; "" when there is no sign-in for its registry (an anonymous pull).
func (s Store) PullAuth(ref string) string {
	host := HostOf(ref)
	e, ok := s[host]
	if !ok || host == "" {
		return ""
	}
	b, err := json.Marshal(e.config(host)) //nolint:gosec // the Docker API takes the sign-in this way
	if err != nil {
		return ""
	}
	return base64.URLEncoding.EncodeToString(b)
}

// BuildAuth is every sign-in, the way the Docker API takes them for a build
// (whose FROM line may name any registry).
func (s Store) BuildAuth() map[string]registry.AuthConfig {
	if len(s) == 0 {
		return nil
	}
	out := make(map[string]registry.AuthConfig, len(s))
	for host, e := range s {
		key := host
		if host == "docker.io" {
			key = hubKey
		}
		out[key] = e.config(host)
	}
	return out
}
