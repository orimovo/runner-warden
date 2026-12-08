//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/orimovo/runner-warden/internal/config"
)

// reexecEnv marks a run that already re-ran itself under the control
// group, so a still-refused socket is reported instead of looping.
const reexecEnv = "RUNNER_WARDEN_REEXEC"

// ensureAccess makes the control socket usable without sudo, so the CLI
// just works for its owner:
//
//   - in the group already (this login) or root: nothing to do;
//   - in the group, but this login started before that: run again under
//     the group with sg, so nobody has to log out;
//   - not in the group, or the socket isn't group-accessible yet: on a
//     terminal, ask once for sudo to add this person and fix the socket,
//     then run again under the group.
func ensureAccess(sock string) error {
	if os.Geteuid() == 0 || unix.Access(sock, unix.R_OK|unix.W_OK) == nil {
		return nil
	}
	fi, err := os.Stat(sock)
	if err != nil {
		return nil // no socket: the service is down, and the call says so
	}
	me, err := user.Current()
	if err != nil {
		return nil
	}
	group, member := socketGroup(fi, me)
	if member && os.Getenv(reexecEnv) == "" {
		return runAsGroup(group) // returns only on failure
	}
	if os.Getenv(reexecEnv) != "" || !ui.Interactive {
		return fmt.Errorf("permission denied on %s: run once `sudo runner-warden grant-access --user %s`, then try again", sock, me.Username)
	}
	fmt.Fprintf(ui.Out, "  %s runner-warden needs your password once, to let %s use it without sudo from now on.\n",
		ui.Mark("item"), ui.Bold(me.Username))
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("permission denied on %s, and sudo is not installed: as root, run `runner-warden grant-access --user %s`", sock, me.Username)
	}
	c := exec.Command(sudo, "--", exe, "grant-access", "--user", me.Username) //nolint:gosec // this binary, with the current account's own name
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("grant-access: %w", err)
	}
	if fi, err = os.Stat(sock); err == nil {
		group, _ = socketGroup(fi, me)
	}
	if group == "" {
		group = config.DefaultControlGroup
	}
	return runAsGroup(group)
}

// socketGroup is the socket's group, and whether the account is listed in
// it (in the group database, whatever this login's groups are).
func socketGroup(fi os.FileInfo, me *user.User) (string, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Gid == 0 || fi.Mode().Perm()&0o060 != 0o060 {
		return "", false
	}
	gid := strconv.FormatUint(uint64(st.Gid), 10)
	g, err := user.LookupGroupId(gid)
	if err != nil {
		return "", false
	}
	ids, _ := me.GroupIds()
	return g.Name, slices.Contains(ids, gid)
}

// runAsGroup runs this command again with group as its group (sg, which
// needs no password for a listed member), so a group added since login
// applies now.
func runAsGroup(group string) error {
	sg, err := exec.LookPath("sg")
	if err != nil {
		return fmt.Errorf("you are in the %s group, but this login started before that: run `newgrp %s` (or log in again)", group, group)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	q := []string{"exec", shQuote(exe)}
	for _, a := range os.Args[1:] {
		q = append(q, shQuote(a))
	}
	env := append(os.Environ(), reexecEnv+"=1")
	return syscall.Exec(sg, []string{"sg", group, "-c", strings.Join(q, " ")}, env) //nolint:gosec // this binary and the person's own arguments, each single-quoted
}

func grantAccessCmd() *cobra.Command {
	var name string
	c := &cobra.Command{
		Use:    "grant-access",
		Short:  "Let an account use the CLI without sudo (root; the CLI runs it for you when needed)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errors.New("grant-access needs root")
			}
			if name == "" {
				name = os.Getenv("SUDO_USER")
			}
			return grantAccess(cmd.Context(), name, func(s string) { fmt.Fprintf(ui.Out, "  %s %s\n", ui.Mark("ok"), s) })
		},
	}
	c.Flags().StringVar(&name, "user", "", "the account to add (default: the one that ran sudo)")
	return c
}

// grantAccess (as root) creates each instance's control group, adds the
// account to it and gives the running service's socket to the group, so it
// works now, without a restart.
func grantAccess(ctx context.Context, name string, done func(string)) error {
	// Each instance: configured ones, and any running service's socket.
	insts := map[string]string{}
	cfgs, _ := filepath.Glob(filepath.Join(config.EtcDir, "*", "config.toml"))
	for _, p := range cfgs {
		if cfg, err := config.Load(p); err == nil {
			insts[cfg.Instance] = cfg.ControlGroup
		}
	}
	socks, _ := filepath.Glob(filepath.Join(config.RunDir, "*.sock"))
	for _, s := range socks {
		if i := strings.TrimSuffix(filepath.Base(s), ".sock"); insts[i] == "" {
			insts[i] = config.DefaultControlGroup
		}
	}
	groups := map[string]bool{}
	for inst, g := range insts {
		if g == "root" {
			continue
		}
		groups[g] = true
		if err := ensureGroup(ctx, g); err != nil {
			return err
		}
		if err := shareSocket(config.SocketPath(inst), g); err != nil {
			return err
		}
	}
	if len(groups) == 0 {
		groups[config.DefaultControlGroup] = true
		if err := ensureGroup(ctx, config.DefaultControlGroup); err != nil {
			return err
		}
	}
	if name == "" || name == "root" {
		return nil
	}
	if _, err := user.Lookup(name); err != nil {
		return fmt.Errorf("no account %q", name)
	}
	for g := range groups {
		if out, err := exec.CommandContext(ctx, "usermod", "-aG", g, name).CombinedOutput(); err != nil { //nolint:gosec // a real account (looked up above) and a configured group
			return fmt.Errorf("usermod: %w: %s", err, strings.TrimSpace(string(out)))
		}
		done(fmt.Sprintf("%s may use runner-warden without sudo (group %s)", name, g))
	}
	return nil
}

func ensureGroup(ctx context.Context, group string) error {
	if _, err := user.LookupGroup(group); err == nil {
		return nil
	}
	if out, err := exec.CommandContext(ctx, "groupadd", "--system", group).CombinedOutput(); err != nil { //nolint:gosec // a configured group name
		return fmt.Errorf("groupadd: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// shareSocket gives a live socket to group, mode 0660 (what the service
// does at its next start).
func shareSocket(sock, group string) error {
	if _, err := os.Stat(sock); err != nil {
		return nil
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return err
	}
	if err := os.Chown(sock, -1, gid); err != nil {
		return err
	}
	return os.Chmod(sock, 0o660) //nolint:gosec // group access is the point
}
