package tartvm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// rustPrelude finds the guest user's rustup (brew's is keg-only) and its home.
const rustPrelude = `export PATH="/opt/homebrew/opt/rustup/bin:$HOME/.cargo/bin:$PATH"
H=${RUSTUP_HOME:-$HOME/.rustup}
R="$H/.rw-ready"
# The toolchain dirs of one channel: "<channel>-<host triple>".
toolchains() { for d in "$H/toolchains/$1"-aarch64-* "$H/toolchains/$1"-x86_64-*; do [ -d "$d" ] && printf '%s\n' "$d"; done; true; }
`

// shq quotes s as one sh or zsh word.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// rustInstallScript installs the pinned toolchain unless the marker says it is
// there. A marker's first line is the channel; the rest name the toolchain
// dirs that installing created: only those are ever pruned.
func rustInstallScript(r core.RustPin) string {
	args := make([]string, len(r.Args))
	for i, a := range r.Args {
		args[i] = shq(a)
	}
	return rustPrelude + `command -v rustup >/dev/null 2>&1 || { echo rw-rust=no-rustup; exit 0; }
C=` + shq(r.Channel) + `
M="$R"/` + shq(r.Key) + `
names() { toolchains "$C" | while IFS= read -r d; do printf '%s\n' "${d##*/}"; done; }
before=$(names)
if [ -n "$before" ] && [ -f "$M" ]; then touch "$M"; echo rw-rust=cached; exit 0; fi
mkdir -p "$R" || exit 1
had() { printf '%s\n' "$before" | grep -qxF -- "$1"; }
rustup ` + strings.Join(args, " ") + ` </dev/null >"$R/.log" 2>&1 || { tail -n 5 "$R/.log" >&2; exit 1; }
# Ours: what this install added, and what earlier markers of the channel own.
own=$({
  names | while IFS= read -r n; do had "$n" || printf '%s\n' "$n"; done
  for f in "$R"/*; do
    [ -f "$f" ] && [ "$(sed -n 1p "$f")" = "$C" ] || continue
    sed 1d "$f" | while IFS= read -r n; do if had "$n"; then printf '%s\n' "$n"; fi; done
  done
} | sort -u)
printf '%s\n' "$C" "$own" > "$M"
echo rw-rust=installed
`
}

// rustPruneScript removes toolchains we installed whose markers were not
// touched for autocache.RustupKeep, never the default one, and day-old
// leftovers in rustup's downloads and tmp.
var rustPruneScript = rustPrelude + `[ -d "$R" ] || exit 0
def=$(rustup default 2>/dev/null | cut -d' ' -f1)
old() { [ -n "$(find "$1" -prune -mtime +` + strconv.Itoa(int(autocache.RustupKeep/(24*time.Hour))) + `)" ]; }
fresh=' '
for f in "$R"/*; do
  [ -f "$f" ] || continue
  old "$f" || fresh="$fresh$(sed -n 1p "$f") "
done
for f in "$R"/*; do
  [ -f "$f" ] && old "$f" || continue
  C=$(sed -n 1p "$f")
  case "$fresh" in
    *" $C "*) ;;
    *) sed 1d "$f" | while IFS= read -r n; do
         case "$n" in ''|.*|*[!A-Za-z0-9._-]*) continue ;; esac
         [ "$n" != "$def" ] && [ -d "$H/toolchains/$n" ] || continue
         rm -rf "$H/toolchains/$n" "$H/update-hashes/$n" && echo "removed=$n"
       done ;;
  esac
  rm -f "$f"
done
for d in "$H/downloads" "$H/tmp"; do
  [ -d "$d" ] && find "$d" -mindepth 1 -maxdepth 1 -mtime +0 -exec rm -rf {} +
done
true
`

// ensureRust installs the toolchain the job's repo pins before its runner
// starts. It never fails the job, which installs it itself. The caller holds
// maint.
func (h *Host) ensureRust(ctx context.Context, r *core.RustPin) {
	if r == nil {
		return
	}
	out, err := h.rust.Ensure(ctx, h.cfg.Name, r.Key, func(ctx context.Context) (toolchain.Outcome, error) {
		s, err := h.guest(ctx, rustInstallScript(*r))
		if err != nil {
			return "", err
		}
		o := toolchain.ParseOutcome(s)
		if o == "" {
			return "", errors.New("unexpected rust install output")
		}
		return o, nil
	})
	switch {
	case err != nil:
		h.log.Warn("rust toolchain pre-install failed, the job installs it", "host", h.cfg.Name, "channel", r.Channel, "error", err.Error())
	case out == toolchain.Installed:
		h.log.Info("rust toolchain installed", "host", h.cfg.Name, "channel", r.Channel)
	case out == toolchain.NoRustup:
		h.log.Debug("no rustup, not pre-installing rust", "host", h.cfg.Name)
	}
}

// pruneRust removes unused toolchains from the guest. The caller holds maint
// and no job is running.
func (h *Host) pruneRust(ctx context.Context) {
	out, err := h.guest(ctx, rustPruneScript)
	if err != nil {
		h.log.Warn("rust toolchain prune failed", "host", h.cfg.Name, "error", err.Error())
		return
	}
	var gone []string
	for _, f := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(f, "removed="); ok {
			gone = append(gone, v)
		}
	}
	if len(gone) > 0 {
		h.rust.Forget(h.cfg.Name)
		h.log.Info("unused rust toolchains removed", "host", h.cfg.Name, "toolchains", gone)
	}
}
