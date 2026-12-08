package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/hookapi"
)

// releaseTag is what `runner-warden update --version` accepts here: a plain
// release tag, nothing a shell or flag parser could read as more.
var releaseTag = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// runUnit starts a transient systemd unit; overridable in tests.
var runUnit = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
}

// selfUpdate installs a release as root for someone in control_group. It
// runs `runner-warden update` in a transient unit, which outlives this
// service's restart and does the same checksum and signature checks as a
// manual update.
func (d *Daemon) selfUpdate(ctx context.Context, req hookapi.UpdateRequest) hookapi.UpdateResponse {
	if !releaseTag.MatchString(req.Version) {
		return hookapi.UpdateResponse{Error: fmt.Sprintf("not a release tag: %q", req.Version)}
	}
	if Version != "dev" && olderThan(req.Version, Version) {
		return hookapi.UpdateResponse{Error: fmt.Sprintf("%s is older than the running %s; downgrade with sudo runner-warden update --version", req.Version, Version)}
	}
	exe, err := os.Executable()
	if err != nil {
		return hookapi.UpdateResponse{Error: err.Error()}
	}
	unit := fmt.Sprintf("runner-warden-update-%d", time.Now().Unix())
	args := []string{"--unit=" + unit, "--collect", "--description=runner-warden update to " + req.Version,
		"--property=After=network-online.target", exe, "update", "--yes", "--version", req.Version}
	if req.RequireSignature {
		args = append(args, "--require-signature")
	}
	d.log.Info("update requested over the control socket", "version", req.Version, "unit", unit)
	if out, err := runUnit(ctx, args...); err != nil {
		return hookapi.UpdateResponse{Error: fmt.Sprintf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))}
	}
	return hookapi.UpdateResponse{Unit: unit}
}

// olderThan compares release tags by their numbers; a pre-release sorts
// before its release.
func olderThan(a, b string) bool {
	pa, pb := tagParts(a), tagParts(b)
	for i := range 3 {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return pa[3] < pb[3]
}

func tagParts(s string) [4]int {
	s = strings.TrimPrefix(s, "v")
	var p [4]int
	p[3] = 1 // a release outranks its pre-releases
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s, p[3] = s[:i], 0
	}
	for i, f := range strings.SplitN(s, ".", 3) {
		fmt.Sscanf(f, "%d", &p[i]) //nolint:errcheck // a non-number stays 0
	}
	return p
}
