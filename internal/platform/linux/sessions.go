package linux

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// sessionSweepEvery is how soon a child of a protected process loses the
// score it inherited.
const sessionSweepEvery = 5 * time.Second

// SessionGuard caps users' login sessions and keeps the low OOM score on the
// processes that hold those sessions up, not on everything they start.
type SessionGuard struct {
	Host  Host
	Log   *slog.Logger
	Users []SessionUser
	// Marker records which slices were limited, so dropping the config lifts them.
	Marker string
}

// SessionUser is one guarded login user.
type SessionUser struct {
	UID int
	// MemoryMax and SwapMax limit the user's slice; 0 leaves one unlimited.
	MemoryMax, SwapMax int64
	// Protect are path.Match globs on a process name or executable path.
	Protect []string
	Score   int
}

// Loop applies the limits and sweeps scores until ctx ends.
func (g SessionGuard) Loop(ctx context.Context) {
	tick := time.NewTicker(sessionSweepEvery)
	defer tick.Stop()
	applied := false
	for {
		if !applied {
			if err := g.Apply(ctx); err != nil {
				g.Log.Warn("session limits not applied", "error", err)
			} else {
				applied = true
			}
		}
		if slices.ContainsFunc(g.Users, func(u SessionUser) bool { return len(u.Protect) > 0 }) {
			if err := g.Sweep(); err != nil {
				g.Log.Warn("session sweep failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Apply sets the limits on each user-<uid>.slice, which holds every login
// session and user service of that user, and lifts limits set earlier on
// slices no longer configured.
func (g SessionGuard) Apply(ctx context.Context) error {
	var units []string
	limits := map[string]SessionUser{}
	for _, u := range g.Users {
		if u.MemoryMax > 0 || u.SwapMax > 0 {
			unit := "user-" + strconv.Itoa(u.UID) + ".slice"
			units = append(units, unit)
			limits[unit] = u
		}
	}
	old, err := os.ReadFile(g.Marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stale := slices.DeleteFunc(strings.Fields(string(old)), func(unit string) bool {
		_, keep := limits[unit]
		return keep
	})
	// Record before limiting, so a limit is never set and then forgotten.
	if all := append(slices.Clone(stale), units...); len(all) > 0 {
		if err := os.WriteFile(g.Marker, []byte(strings.Join(all, "\n")+"\n"), 0o600); err != nil { //nolint:gosec // a fixed file in the state dir
			return err
		}
	}
	for _, unit := range stale {
		if err := g.setLimits(ctx, unit, 0, 0); err != nil {
			return err
		}
	}
	for _, unit := range units {
		if err := g.setLimits(ctx, unit, limits[unit].MemoryMax, limits[unit].SwapMax); err != nil {
			return err
		}
	}
	if len(stale) == 0 {
		return nil
	}
	if len(units) == 0 {
		return os.Remove(g.Marker)
	}
	return os.WriteFile(g.Marker, []byte(strings.Join(units, "\n")+"\n"), 0o600)
}

func (g SessionGuard) setLimits(ctx context.Context, unit string, memMax, swapMax int64) error {
	limit := func(n int64) string {
		if n <= 0 {
			return "infinity"
		}
		return strconv.FormatInt(n, 10)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// --runtime: the service runs with /etc read-only, and the limit is
	// applied again at every start anyway.
	return g.Host.run(ctx, "systemctl", "set-property", "--runtime", unit,
		"MemoryMax="+limit(memMax), "MemorySwapMax="+limit(swapMax))
}

// Sweep gives each user's protected processes their Score, and resets to 0 any
// other process of theirs that carries it: a score is inherited by every child.
func (g SessionGuard) Sweep() error {
	proc := g.Host.path("/proc")
	entries, err := os.ReadDir(proc)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		uid, ok := processUID(dir)
		i := slices.IndexFunc(g.Users, func(u SessionUser) bool { return u.UID == uid })
		if !ok || i < 0 || len(g.Users[i].Protect) == 0 {
			continue
		}
		u := g.Users[i]
		file := filepath.Join(dir, "oom_score_adj")
		b, err := os.ReadFile(file) //nolint:gosec // procfs path
		if err != nil {
			continue // exited
		}
		have, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			continue
		}
		want := have
		switch {
		case u.protects(dir):
			want = u.Score
		case have == u.Score:
			want = 0
		}
		if want == have {
			continue
		}
		err = os.WriteFile(file, []byte(strconv.Itoa(want)), 0o644) //nolint:gosec // procfs path
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("pid %d: %w", pid, err))
			continue
		}
		g.Log.Debug("session process score set", "pid", pid, "from", have, "to", want)
	}
	return errors.Join(errs...)
}

func (u SessionUser) protects(dir string) bool {
	var names []string
	if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil { //nolint:gosec // procfs path
		names = append(names, strings.TrimSuffix(string(b), "\n"))
	}
	if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
		names = append(names, strings.TrimSuffix(exe, " (deleted)"))
	}
	for _, p := range u.Protect {
		for _, n := range names {
			if ok, _ := path.Match(p, n); ok {
				return true
			}
		}
	}
	return false
}

// processUID is the real uid from /proc/<pid>/status.
func processUID(dir string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "status")) //nolint:gosec // procfs path
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			f := strings.Fields(rest)
			if len(f) == 0 {
				return 0, false
			}
			uid, err := strconv.Atoi(f[0])
			return uid, err == nil
		}
	}
	return 0, false
}
