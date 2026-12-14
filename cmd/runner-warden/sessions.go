package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/platform/linux"
)

var errSystemUser = errors.New("root and system users cannot be guarded")

// sessionGuard builds the guard from [[sessions]]. An unusable entry is logged
// and skipped: it must not stop the runners.
func sessionGuard(ctx context.Context, cfg *config.Config, log *slog.Logger) linux.SessionGuard {
	g := linux.SessionGuard{Log: log, Marker: filepath.Join(cfg.StateDir, "session-slices")}
	for _, s := range cfg.SessionShares() {
		uid, err := loginUID(s.User)
		if err != nil {
			log.Warn("session entry ignored", "user", s.User, "error", err)
			continue
		}
		if s.Restricted {
			bad, err := linux.Accounts{}.Privileged(ctx, s.User, cfg.ControlGroup)
			if err != nil || len(bad) > 0 {
				log.Warn("restricted user has privileges", "user", s.User, "groups", bad, "error", err)
			}
		}
		g.Users = append(g.Users, linux.SessionUser{
			UID: uid, MemoryMax: int64(s.MemoryMax), SwapMax: int64(s.SwapMax),
			Protect: s.Protect, Score: s.ProtectScore,
		})
	}
	return g
}

// loginUID refuses root and system accounts: limiting those slices, or
// rescoring their processes, would reach host services.
func loginUID(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, err
	}
	if uid < 1000 {
		return 0, errSystemUser
	}
	return uid, nil
}

// restrictedSessions are the accounts setup creates or checks.
func restrictedSessions(cfg *config.Config) []config.Session {
	var out []config.Session
	for _, s := range cfg.Sessions {
		if s.Restricted {
			out = append(out, s)
		}
	}
	return out
}

func ensureRestrictedUsers(ctx context.Context, out io.Writer, cfg *config.Config) error {
	for _, s := range restrictedSessions(cfg) {
		if err := (linux.Accounts{}).EnsureRestricted(ctx, s.User, s.AuthorizedKeys, cfg.ControlGroup); err != nil {
			return fmt.Errorf("restricted user %s: %w", s.User, err)
		}
		fmt.Fprintf(out, "✓ restricted user %s (%d SSH keys)\n", s.User, len(s.AuthorizedKeys))
	}
	return nil
}
