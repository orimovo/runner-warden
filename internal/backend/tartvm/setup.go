package tartvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
)

// setupTimeout bounds one run of macos.setup (Homebrew installs, Xcode bits).
const setupTimeout = 60 * time.Minute

// setupKey names the script the guest last ran in full; a new VM has none.
func setupKey(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:12])
}

// setupScript runs script in the guest unless the marker says this exact
// script already ran there. It prints "current" or "ran", or exits non-zero
// with the end of the script's output.
func (h *Host) setupScript(script string) string {
	key := setupKey(script)
	return `B=` + h.base() + `
M="$B/setup.sha"
[ "$(cat "$M" 2>/dev/null)" = "` + key + `" ] && { echo current; exit 0; }
mkdir -p "$B"
F="$B/setup.zsh"
cat > "$F" <<'` + config.MacSetupEnd + `'
` + strings.TrimSuffix(script, "\n") + `
` + config.MacSetupEnd + `
if /bin/zsh -l -e "$F" > "$B/setup.log" 2>&1 </dev/null; then
  echo "` + key + `" > "$M"
  echo ran
else
  rc=$?
  tail -n 20 "$B/setup.log" >&2
  exit $rc
fi`
}

// ensureSetup runs macos.setup in the guest when it has not run this script
// yet. The caller holds maint, so no job starts while it runs. A failure is
// shown in status and retried with backoff; until then the last error is
// returned without running the script again.
func (h *Host) ensureSetup(ctx context.Context) error {
	if strings.TrimSpace(h.cfg.Setup) == "" {
		return nil
	}
	name := h.cfg.Name
	if !h.repairs.Due(name, core.StepMacSetup) {
		r, _ := h.repairs.Get(name, core.StepMacSetup)
		return fmt.Errorf("%s (retried at %s)", r.Error, r.NextTry.Format(time.RFC3339))
	}
	end, ok := h.cfg.Guard.Begin("macos setup")
	if !ok {
		return errors.New("macos setup: waiting for a restart")
	}
	defer end()
	h.repairs.Start(name, core.MacOS, core.StepMacSetup)
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	out, err := h.guest(ctx, h.setupScript(h.cfg.Setup))
	if err != nil {
		err = fmt.Errorf("macos setup: %w", err)
	}
	h.repairs.Done(name, core.MacOS, core.StepMacSetup, err)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "ran" {
		h.log.Info("mac guest setup ran", "host", name, "setup", setupKey(h.cfg.Setup))
	}
	return nil
}

// jobPathScript sets JOBPATH to the guest user's login-shell PATH, as the
// runner's own env.sh would record it, so what setup installs is found. A
// value that would break the plist falls back to launchd's default.
const jobPathScript = `JOBPATH=$(/bin/zsh -l -c 'printf %s "$PATH"' 2>/dev/null </dev/null || true)
case "$JOBPATH" in ""|*[\<\>\&]*) JOBPATH=/usr/bin:/bin:/usr/sbin:/sbin ;; esac
`
