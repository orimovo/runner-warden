// Package cloudlink is an instance's optional link to runner-warden Cloud,
// the hosted dashboard. A linked daemon opens one outbound HTTPS connection
// (nothing listens on the host), reports what `status` and `cleanup
// --dry-run` already show, and carries out the few commands the host's own
// cap allows. Without a link it does nothing.
//
// The link is made with a one-time code from the dashboard: the host makes
// an Ed25519 key pair, sends the public half with the code, and gets back a
// host token and the service's command-signing key. The protocol is in
// docs/cloud-protocol.md.
package cloudlink

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

// DefaultServer is runner-warden Cloud's address; RUNNER_WARDEN_CLOUD_URL
// or `cloud link --server` override it.
var DefaultServer = "https://warden.orimovo.co.uk"

// Server is the address a new link uses.
func Server(flag string) string {
	if flag != "" {
		return flag
	}
	if s := os.Getenv("RUNNER_WARDEN_CLOUD_URL"); s != "" {
		return s
	}
	return DefaultServer
}

// Link is a stored link. The private key and token never leave the host
// except as signatures and the bearer header to Server.
type Link struct {
	Server        string    `json:"server"`
	HostID        string    `json:"host_id"`
	HostName      string    `json:"host_name"`
	Workspace     string    `json:"workspace"`
	WorkspaceName string    `json:"workspace_name,omitempty"`
	Token         string    `json:"token"`
	PrivateKey    []byte    `json:"private_key"` // ed25519 seed + public key
	ServerKey     []byte    `json:"server_key"`  // verifies commands
	LinkedAt      time.Time `json:"linked_at"`
	// Revoked is set when the service refused the token: the agent stops
	// until the host is linked again.
	Revoked string `json:"revoked,omitempty"`
}

// Info is a link without its secrets, plus how the connection is doing.
type Info struct {
	Linked        bool      `json:"linked"`
	Server        string    `json:"server,omitempty"`
	HostID        string    `json:"host_id,omitempty"`
	HostName      string    `json:"host_name,omitempty"`
	Workspace     string    `json:"workspace,omitempty"`
	WorkspaceName string    `json:"workspace_name,omitempty"`
	LinkedAt      time.Time `json:"linked_at,omitzero"`
	Revoked       string    `json:"revoked,omitempty"`
	Actions       string    `json:"actions,omitempty"` // the host's cap
	Connected     bool      `json:"connected,omitempty"`
	LastReport    time.Time `json:"last_report,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	Watching      bool      `json:"watching,omitempty"` // someone has the host open
}

// Info drops the secrets.
func (l *Link) Info() Info {
	if l == nil {
		return Info{}
	}
	return Info{Linked: true, Server: l.Server, HostID: l.HostID, HostName: l.HostName, Workspace: l.Workspace,
		WorkspaceName: l.WorkspaceName, LinkedAt: l.LinkedAt, Revoked: l.Revoked}
}

func (l *Link) valid() error {
	switch {
	case l.Server == "" || l.HostID == "" || l.Token == "":
		return errors.New("incomplete link")
	case len(l.PrivateKey) != ed25519.PrivateKeySize:
		return errors.New("bad host key")
	case len(l.ServerKey) != ed25519.PublicKeySize:
		return errors.New("bad server key")
	}
	return nil
}

// configPath is the instance's config; tests point it elsewhere.
var configPath = config.Path

// Path is where an instance keeps its link, beside its config.
func Path(instance string) string {
	return filepath.Join(filepath.Dir(configPath(instance)), "cloud-link.json")
}

// Load reads the link; nil with no error when there is none. A file others
// can read is refused.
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
	if err := l.valid(); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &l, nil
}

// Save writes the link, readable by root only.
func Save(instance string, l Link) error {
	if err := l.valid(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(l, "", "  ") //nolint:gosec // the link file holds the host key by design; written 0600, root only
	if err != nil {
		return err
	}
	p := Path(instance)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".cloud-link.*")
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
	if err := os.Remove(Path(instance)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
