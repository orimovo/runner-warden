package winvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/orimovo/runner-warden/internal/core"
)

// hostSetupKey changes whenever the bundled baseline does, so a release with a
// new baseline sets every [[windows.host]] up again.
func hostSetupKey() string {
	sum := sha256.Sum256([]byte(Embedded("baseline.ps1")))
	return hex.EncodeToString(sum[:12])
}

// setupFile records the hostSetupKey a host was last set up with.
func (p *Pool) setupFile(name string) string { return filepath.Join(p.vmStateDir(name), "setup.key") }

// loadSetupKeys reads each host's record, so a `windows host-setup` run from
// the CLI is seen by the service.
func (p *Pool) loadSetupKeys() {
	keys := map[string]string{}
	for _, name := range p.order {
		if !p.vms[name].IsRemote() {
			continue
		}
		if b, err := os.ReadFile(p.setupFile(name)); err == nil {
			keys[name] = strings.TrimSpace(string(b))
		}
	}
	p.mu.Lock()
	for name, k := range keys {
		p.setupKeys[name] = k
	}
	p.mu.Unlock()
}

func (p *Pool) recordSetup(name string) error {
	if err := os.MkdirAll(p.vmStateDir(name), 0o700); err != nil {
		return err
	}
	key := hostSetupKey()
	if err := os.WriteFile(p.setupFile(name), []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	p.mu.Lock()
	p.setupKeys[name] = key
	p.mu.Unlock()
	return nil
}

// setUpLocked reports whether vm may take jobs as far as setup goes: a local
// VM always (provision sets it up), a remote host once it has been set up
// with some baseline. An older baseline keeps it working while it is redone.
func (p *Pool) setUpLocked(vm string) bool {
	return !p.vms[vm].IsRemote() || p.setupKeys[vm] != ""
}

// HostSetupPending lists the reachable [[windows.host]] entries whose setup is
// missing or older than this release's baseline, and whose retry is due. A
// host that is down is marked pending until it answers.
func (p *Pool) HostSetupPending() []string {
	p.loadSetupKeys()
	key := hostSetupKey()
	type want struct {
		name string
		up   bool
	}
	var ws []want
	p.mu.Lock()
	for _, name := range p.order {
		if p.vms[name].IsRemote() && p.setupKeys[name] != key {
			ws = append(ws, want{name, p.up[name]})
		}
	}
	p.mu.Unlock()
	var out []string
	for _, w := range ws {
		switch {
		case !w.up:
			p.repairs.Pending(w.name, core.Windows, core.StepHostSetup)
		case p.repairs.Due(w.name, core.StepHostSetup):
			out = append(out, w.name)
		}
	}
	return out
}

// AutoSetupHost sets a host up as `runner-warden windows host-setup` does and
// records the outcome for status; a failure is retried with backoff.
func (p *Pool) AutoSetupHost(ctx context.Context, name string) error {
	p.repairs.Start(name, core.Windows, core.StepHostSetup)
	err := p.SetupHost(ctx, name, "")
	p.repairs.Done(name, core.Windows, core.StepHostSetup, err)
	return err
}

// Repairs is every self-setup step tried on a VM or host since the service
// started, with its state and last error.
func (p *Pool) Repairs() []core.Repair { return p.repairs.List() }

// SetGuard makes the installs a job's repo asks for operations a restart
// waits for. Call it before the pool serves jobs.
func (p *Pool) SetGuard(g core.OpGuard) { p.cfg.Guard = g }
