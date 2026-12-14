package linux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// privilegedGroups each give root, or close to it.
var privilegedGroups = []string{"root", "sudo", "wheel", "admin", "docker", "lxd", "incus", "incus-admin", "libvirt", "disk", "shadow"}

const (
	keysBegin = "# BEGIN runner-warden keys"
	keysEnd   = "# END runner-warden keys"
)

// Accounts manages restricted login users.
type Accounts struct {
	// Run executes a command with stdin and returns its stdout; nil uses exec.
	Run func(ctx context.Context, stdin, name string, args ...string) (string, error)
}

func (a Accounts) run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	if a.Run != nil {
		return a.Run(ctx, stdin, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed programs, user name from the validated config
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w", name, err)
	}
	return string(out), nil
}

// Privileged returns the groups of user that would undo its restriction.
// extra adds groups privileged on this host, such as the control group.
func (a Accounts) Privileged(ctx context.Context, user string, extra ...string) ([]string, error) {
	out, err := a.run(ctx, "", "id", "-nG", "--", user)
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, g := range strings.Fields(out) {
		if slices.Contains(privilegedGroups, g) || slices.Contains(extra, g) {
			bad = append(bad, g)
		}
	}
	return bad, nil
}

// EnsureRestricted creates user if it is missing, refuses one that has
// privileged groups or sudo rules, and installs keys as its authorized SSH
// keys. It never removes an account or changes its groups.
func (a Accounts) EnsureRestricted(ctx context.Context, user string, keys []string, extraGroups ...string) error {
	entry, err := a.run(ctx, "", "getent", "passwd", user)
	if err != nil {
		if _, err := a.run(ctx, "", "useradd", "--create-home", "--user-group", "--shell", "/bin/bash", "--", user); err != nil {
			return err
		}
		if entry, err = a.run(ctx, "", "getent", "passwd", user); err != nil {
			return err
		}
	}
	fields := strings.Split(strings.TrimSpace(entry), ":")
	if len(fields) < 7 {
		return errors.New("unreadable passwd entry")
	}
	home := fields[5]
	bad, err := a.Privileged(ctx, user, extraGroups...)
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		return fmt.Errorf("%s is in privileged groups (%s): remove it from them or drop restricted", user, strings.Join(bad, ", "))
	}
	// Rules can name a user directly, which no group shows.
	if out, err := a.run(ctx, "", "sudo", "-n", "-l", "-U", user); err == nil && !strings.Contains(out, "is not allowed to run sudo") {
		return fmt.Errorf("%s has sudo rules: remove them or drop restricted", user)
	}
	return a.installKeys(ctx, user, home, keys)
}

// installKeys replaces the managed block of authorized_keys. It runs as the
// user: root writing into a directory the user controls could be redirected by
// a symlink.
func (a Accounts) installKeys(ctx context.Context, user, home string, keys []string) error {
	as := func(stdin, script string) (string, error) {
		return a.run(ctx, stdin, "runuser", "-u", user, "--", "env", "HOME="+home, "sh", "-c", script)
	}
	old, err := as("", `cat "$HOME/.ssh/authorized_keys" 2>/dev/null || true`)
	if err != nil {
		return err
	}
	want := authorizedKeys(old, keys)
	if want == old {
		return nil
	}
	_, err = as(want, `umask 077 && mkdir -p "$HOME/.ssh" && cat > "$HOME/.ssh/authorized_keys.new" && mv "$HOME/.ssh/authorized_keys.new" "$HOME/.ssh/authorized_keys"`)
	return err
}

// authorizedKeys is old with the managed block holding keys; lines outside the
// block are kept.
func authorizedKeys(old string, keys []string) string {
	var kept []string
	inside := false
	for _, line := range strings.Split(strings.TrimRight(old, "\n"), "\n") {
		switch {
		case line == keysBegin:
			inside = true
		case line == keysEnd:
			inside = false
		case !inside && (line != "" || len(kept) > 0):
			kept = append(kept, line)
		}
	}
	if len(keys) > 0 {
		kept = append(append(append(kept, keysBegin), keys...), keysEnd)
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "\n") + "\n"
}
