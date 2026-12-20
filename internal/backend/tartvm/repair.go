package tartvm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hostsetup"
)

// stepVM is starting a Mac's stopped tart VM.
const stepVM = "vm"

// vmBootGrace is how long a VM runner-warden started has to answer before a
// silent guest counts as a failure.
const vmBootGrace = 5 * time.Minute

// shellSafe is what a VM name or tart path must look like to go into a script.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)

// Repairs is the host's self-setup steps since the service started.
func (h *Host) Repairs() []core.Repair { return h.repairs.List() }

// AgentLabel is the launchd agent runner-warden installs on a Mac to keep a
// tart VM running.
func AgentLabel(vm string) string { return "com.orimovo.runner-warden.tart." + vm }

// startVMScript installs a launchd agent in the Mac user's session that runs
// the VM and restarts it if it stops, and loads it.
func startVMScript(tart, vm string) string {
	l := AgentLabel(vm)
	return `set -e
L='` + l + `'
P="$HOME/Library/LaunchAgents/$L.plist"
mkdir -p "$HOME/Library/LaunchAgents"
cat > "$P" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + l + `</string>
<key>ProgramArguments</key><array><string>` + tart + `</string><string>run</string><string>` + vm + `</string><string>--no-graphics</string></array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><true/>
</dict></plist>
PLIST
D="gui/$(id -u)"
launchctl print "$D" >/dev/null 2>&1 || D="user/$(id -u)"
launchctl bootout "$D/$L" 2>/dev/null || true
launchctl bootstrap "$D" "$P"
echo started`
}

// repairVM runs when the guest did not answer: if the Mac answers and its VM
// is stopped, it starts the VM under a launchd agent that keeps it up. A Mac
// that does not answer leaves the step pending; a VM that is running but
// silent past its boot grace, or missing, is a failure retried with backoff.
func (h *Host) repairVM(ctx context.Context) {
	name := h.cfg.Name
	vms, err := hostsetup.TartVMs(ctx, h.cfg.Cmd, h.cfg.Tart)
	if err != nil {
		h.repairs.Pending(name, core.MacOS, stepVM)
		return
	}
	if !h.repairs.Due(name, stepVM) {
		return
	}
	i := slices.IndexFunc(vms, func(v hostsetup.TartVM) bool { return v.Name == h.cfg.VM })
	switch {
	case i < 0:
		h.repairs.Done(name, core.MacOS, stepVM, fmt.Errorf("tart VM %q does not exist on the Mac", h.cfg.VM))
		return
	case vms[i].Running:
		h.stateMu.Lock()
		booting := !h.vmStarted.IsZero() && h.cfg.Now().Sub(h.vmStarted) < vmBootGrace
		h.stateMu.Unlock()
		if !booting {
			h.repairs.Done(name, core.MacOS, stepVM, errors.New("tart VM is running but its guest agent does not answer"))
		}
		return
	case !shellSafe.MatchString(h.cfg.VM) || !shellSafe.MatchString(h.cfg.Tart):
		h.repairs.Done(name, core.MacOS, stepVM, errors.New("VM name or tart path is not shell-safe; start the VM yourself"))
		return
	}
	end, ok := h.cfg.Guard.Begin("mac vm start")
	if !ok {
		return // a restart is waiting; the next probe tries again
	}
	defer end()
	h.repairs.Start(name, core.MacOS, stepVM)
	_, errs, code, err := h.cfg.Cmd.Command(ctx, "/bin/sh -s", startVMScript(h.cfg.Tart, h.cfg.VM))
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, tail(errs))
	}
	h.repairs.Done(name, core.MacOS, stepVM, err)
	if err != nil {
		h.log.Warn("starting mac VM failed", "host", name, "vm", h.cfg.VM, "error", err.Error())
		return
	}
	h.stateMu.Lock()
	h.vmStarted = h.cfg.Now()
	h.stateMu.Unlock()
	h.log.Info("mac VM was stopped; started it under a launchd agent", "host", name, "vm", h.cfg.VM, "agent", AgentLabel(h.cfg.VM))
}
