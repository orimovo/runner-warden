package linuxhost

import (
	"context"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hostsetup"
)

// Repairs is the host's self-setup steps since the service started.
func (h *Host) Repairs() []core.Repair { return h.repairs.List() }

// repairHost runs `host add`'s checks on a host whose Docker backend could
// not be prepared and applies their fixes (Docker Engine, a WSL distro's
// keepalive task), with backoff between failed attempts. It reports whether
// anything was fixed, so the caller tries again.
func (h *Host) repairHost(ctx context.Context) bool {
	if !h.repairs.Due(h.cfg.Name, core.StepHostSetup) {
		return false
	}
	end, ok := h.cfg.Guard.Begin("linux host setup")
	if !ok {
		return false // a restart is waiting; the next probe tries again
	}
	defer end()
	h.repairs.Start(h.cfg.Name, core.Linux, core.StepHostSetup)
	checks := hostsetup.LinuxChecks(ctx, h.cfg.Cmd, h.cfg.Exec, h.distro())
	fixed, err := hostsetup.AutoFix(ctx, checks)
	h.repairs.Done(h.cfg.Name, core.Linux, core.StepHostSetup, err)
	if err != nil {
		h.log.Warn("linux host setup failed", "host", h.cfg.Name, "error", err.Error())
	} else if len(fixed) > 0 {
		h.log.Info("linux host set up", "host", h.cfg.Name, "fixed", fixed)
	}
	return len(fixed) > 0
}

// ensureKeepalive registers the startup task that keeps a WSL distro up
// (WSL stops an idle distro, and its jobs with it), once per service start
// and again after a failure.
func (h *Host) ensureKeepalive(ctx context.Context) {
	d := h.distro()
	if d == "" || h.keepaliveOK.Load() || !h.repairs.Due(h.cfg.Name, stepKeepalive) {
		return
	}
	end, ok := h.cfg.Guard.Begin("wsl keepalive setup")
	if !ok {
		return
	}
	defer end()
	h.repairs.Start(h.cfg.Name, core.Linux, stepKeepalive)
	_, err := hostsetup.AutoFix(ctx, []hostsetup.Check{hostsetup.WSLKeepaliveCheck(ctx, h.cfg.Cmd, d)})
	h.repairs.Done(h.cfg.Name, core.Linux, stepKeepalive, err)
	if err != nil {
		h.log.Warn("wsl keepalive setup failed", "host", h.cfg.Name, "error", err.Error())
		return
	}
	h.keepaliveOK.Store(true)
}

// stepKeepalive is a WSL host's keepalive task.
const stepKeepalive = "wsl-keepalive"

func (h *Host) distro() string { return hostsetup.WSLDistro(h.cfg.Exec) }
