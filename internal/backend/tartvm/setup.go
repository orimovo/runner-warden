package tartvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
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
// yet. The caller holds maint, so no job starts while it runs.
func (h *Host) ensureSetup(ctx context.Context) error {
	if strings.TrimSpace(h.cfg.Setup) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	out, err := h.guest(ctx, h.setupScript(h.cfg.Setup))
	if err != nil {
		return fmt.Errorf("macos setup: %w", err)
	}
	if strings.TrimSpace(out) == "ran" {
		h.log.Info("mac guest setup ran", "host", h.cfg.Name, "setup", setupKey(h.cfg.Setup))
	}
	return nil
}

// jobPathScript sets JOBPATH to the guest user's login-shell PATH, as the
// runner's own env.sh would record it, so what setup installs is found. A
// value that would break the plist falls back to launchd's default.
const jobPathScript = `JOBPATH=$(/bin/zsh -l -c 'printf %s "$PATH"' 2>/dev/null </dev/null || true)
case "$JOBPATH" in ""|*[\<\>\&]*) JOBPATH=/usr/bin:/bin:/usr/sbin:/sbin ;; esac
`
