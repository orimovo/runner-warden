package tartvm

import (
	"context"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

// packagesTimeout bounds one job's package installs.
const packagesTimeout = 60 * time.Minute

// wantedPackages are the macos.package entries a job gets: every one that is
// not on_demand, and the on_demand ones its repo names. Unknown names are
// returned apart.
func wantedPackages(all []config.MacPackage, names []string) (want []config.MacPackage, unknown []string) {
	asked := map[string]bool{}
	for _, n := range names {
		asked[n] = true
	}
	for _, p := range all {
		if !p.OnDemand || asked[p.Name] {
			want = append(want, p)
		}
		delete(asked, p.Name)
	}
	for _, n := range names {
		if asked[n] {
			unknown = append(unknown, n)
			delete(asked, n)
		}
	}
	return want, unknown
}

// checkPath renders a check path for sh: a leading ~/ is the guest user's
// home. Config validation keeps quotes and newlines out.
func checkPath(c string) string {
	if rest, ok := strings.CutPrefix(c, "~/"); ok {
		return `"$HOME"'/` + rest + `'`
	}
	return `'` + c + `'`
}

// packagesScript installs each package whose check path is missing, one line
// per package: "present <name>", "installed <name>" or "failed <name>".
func (h *Host) packagesScript(ps []config.MacPackage) string {
	var b strings.Builder
	b.WriteString("B=" + h.base() + "\nmkdir -p \"$B\"\n")
	for _, p := range ps {
		c := checkPath(p.Check)
		b.WriteString(`if [ -e ` + c + ` ]; then echo "present ` + p.Name + `"; else
F="$B/pkg-` + p.Name + `.zsh"
cat > "$F" <<'` + config.MacSetupEnd + `'
` + strings.TrimSuffix(p.Script, "\n") + `
` + config.MacSetupEnd + `
if /bin/zsh -l -e "$F" > "$B/pkg-` + p.Name + `.log" 2>&1 </dev/null && [ -e ` + c + ` ]; then echo "installed ` + p.Name + `"
else echo "failed ` + p.Name + `"; tail -n 5 "$B/pkg-` + p.Name + `.log" >&2; fi
fi
`)
	}
	return b.String()
}

// ensurePackages installs the job's macos.package entries that are missing
// in the guest. The caller holds maint. It never fails the job, which can
// install a tool itself.
func (h *Host) ensurePackages(ctx context.Context, names []string) {
	want, unknown := wantedPackages(h.cfg.Packages, names)
	if len(unknown) > 0 {
		h.log.Warn("repo names macos tools the host config does not list", "host", h.cfg.Name, "tools", unknown)
	}
	if len(want) == 0 {
		return
	}
	end, ok := h.cfg.Guard.Begin("mac packages")
	if !ok {
		return // a restart is waiting; the job installs them itself
	}
	defer end()
	ctx, cancel := context.WithTimeout(ctx, packagesTimeout)
	defer cancel()
	out, err := h.guest(ctx, h.packagesScript(want))
	var installed, failed []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 2 && f[0] == "installed":
			installed = append(installed, f[1])
		case len(f) == 2 && f[0] == "failed":
			failed = append(failed, f[1])
		}
	}
	if len(installed) > 0 {
		h.log.Info("mac packages installed", "host", h.cfg.Name, "packages", installed)
	}
	if err != nil || len(failed) > 0 {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		h.log.Warn("mac packages failed, the job installs them", "host", h.cfg.Name, "packages", failed, "error", msg)
	}
}
