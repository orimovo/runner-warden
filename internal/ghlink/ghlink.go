// Package ghlink is an instance's link to a GitHub account: one sign-in,
// made in the setup or config wizard, that the service uses to read its
// config from GitHub and to pull images from GitHub's registry (ghcr.io),
// here and on linked hosts.
//
// The sign-in is runner-warden's own OAuth app, through GitHub's device
// flow (a code to enter at github.com/login/device), so a host needs
// nothing else installed. Without a client ID in this build it falls back
// to the GitHub CLI's sign-in.
//
// ghcr.io takes only classic-scope tokens, so the link asks for "repo"
// (read private config repos) and "read:packages". "repo" also allows
// writes: a token of your own (token_file, `registry login`) stays the
// narrower choice and always wins over the link.
package ghlink

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

// ClientID is runner-warden's OAuth app (public: device flow needs no
// secret). Set at build time with
// -X github.com/orimovo/runner-warden/internal/ghlink.ClientID=...;
// RUNNER_WARDEN_GITHUB_CLIENT_ID overrides it.
var ClientID = "Ov23liHviQTkxbnddEXo"

// Scopes the link asks for.
var Scopes = []string{"repo", "read:packages"}

// Ways a link was made.
const (
	ViaDevice = "device" // runner-warden's own sign-in
	ViaGH     = "gh"     // the GitHub CLI's sign-in
)

// Link is a stored sign-in.
type Link struct {
	PreviousTokenHash string `json:"previous_token_hash,omitempty"`
	Renewal
	Login    string    `json:"login"`
	Token    string    `json:"token"`
	Scopes   []string  `json:"scopes,omitempty"`
	Via      string    `json:"via"`
	LinkedAt time.Time `json:"linked_at"`
}

// Info is a link without its token, for status and the CLI.
type Info struct {
	Linked   bool      `json:"linked"`
	Login    string    `json:"login,omitempty"`
	Scopes   []string  `json:"scopes,omitempty"`
	Via      string    `json:"via,omitempty"`
	LinkedAt time.Time `json:"linked_at,omitzero"`
}

// Info drops the token.
func (l *Link) Info() Info {
	if l == nil {
		return Info{}
	}
	return Info{Linked: true, Login: l.Login, Scopes: l.Scopes, Via: l.Via, LinkedAt: l.LinkedAt}
}

// configPath is the instance's config; tests point it elsewhere.
var configPath = config.Path

// Path is where an instance keeps its link, beside its config.
func Path(instance string) string {
	return filepath.Join(filepath.Dir(configPath(instance)), "github-link.json")
}

// Load reads the link; nil with no error when there is none. A file others
// can read is refused, as for the token file.
func Load(instance string) (*Link, error) {
	p := Path(instance)
	f, err := os.Open(p) //nolint:gosec // fixed path beside the root-owned config
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by others (mode %04o): chmod 600 it", p, st.Mode().Perm())
	}
	var l Link
	if err := json.NewDecoder(f).Decode(&l); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if l.Token == "" {
		return nil, fmt.Errorf("%s holds no token", p)
	}
	return &l, nil
}

// Token is the link's token, or "" when there is none (or it is broken).
func Token(instance string) string {
	l, err := Load(instance)
	if err != nil || l == nil {
		return ""
	}
	return l.Token
}

// Save writes the link, readable by root only.
func Save(instance string, l Link) error {
	linkMu.Lock()
	defer linkMu.Unlock()
	return save(instance, l)
}

func save(instance string, l Link) error {
	if l.Token == "" {
		return errors.New("no token to save")
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(Path(instance), b)
}

func writePrivate(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".github-link.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename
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
	return os.Rename(tmp.Name(), p)
}

// Remove deletes the link; none is not an error.
func Remove(instance string) error {
	linkMu.Lock()
	defer linkMu.Unlock()
	if err := os.Remove(Path(instance)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
