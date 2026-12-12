package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// Instances share a binary, so they must also share the schedule and claim
// each check once. No Cloud connection is needed.
type updateSchedule struct {
	dir       string
	systemctl func(context.Context, ...string) ([]byte, error)
}

type scheduleState struct {
	Enabled   bool      `json:"enabled"`
	Next      time.Time `json:"next"`
	Migrating bool      `json:"migrating,omitempty"`
}

var dailyUpdates = updateSchedule{dir: config.StateDir, systemctl: func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "systemctl", args...).Output()
}}

func checkTime(day time.Time) time.Time {
	// Spread GitHub requests across the old 04:00–06:00 local window.
	return time.Date(day.Year(), day.Month(), day.Day(), 4, rand.IntN(120), 0, 0, day.Location()) //nolint:gosec // scheduling jitter only
}

func firstCheck(now time.Time) time.Time {
	at := checkTime(now)
	if at.After(now) {
		return at
	}
	return checkTime(now.AddDate(0, 0, 1))
}

func (s updateSchedule) load() (scheduleState, error) {
	var st scheduleState
	b, err := os.ReadFile(filepath.Join(s.dir, "auto-update.json"))
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

func (s updateSchedule) save(st scheduleState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".update-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(s.dir, "auto-update.json"))
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

const legacyTimer = "runner-warden-update.timer"

// Save the old preference before retiring the timer. If interrupted, retry
// retirement before allowing the built-in scheduler to launch anything.
func (s updateSchedule) initialize(ctx context.Context, now time.Time) (scheduleState, error) {
	st, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		st = scheduleState{Enabled: true, Next: firstCheck(now)}
		out, e := s.systemctl(ctx, "show", "--property=LoadState,UnitFileState,ActiveState", legacyTimer)
		if e != nil {
			return st, fmt.Errorf("inspect legacy update timer: %w", e)
		}
		props := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(line, "=")
			props[k] = v
		}
		switch props["LoadState"] {
		case "not-found":
		case "masked":
			st.Enabled = false
		case "loaded":
			st.Enabled = props["UnitFileState"] == "enabled" || props["UnitFileState"] == "enabled-runtime"
			st.Migrating = st.Enabled || props["ActiveState"] == "active"
		default:
			return st, errors.New("unknown legacy update timer state")
		}
		if err = s.save(st); err != nil {
			return st, err
		}
	} else if err != nil {
		return st, err
	}
	if st.Migrating {
		if _, err = s.systemctl(ctx, "disable", "--now", legacyTimer); err != nil {
			return st, fmt.Errorf("retire legacy update timer: %w", err)
		}
		st.Migrating = false
		err = s.save(st)
	}
	return st, err
}

func (s updateSchedule) status(context.Context) string {
	st, err := s.load()
	if err != nil || st.Migrating {
		return "unavailable"
	}
	if st.Enabled {
		return "on"
	}
	return "off"
}

// Serialize setup, Cloud changes and the daily claim across daemon processes.
// Closing the file releases the advisory lock, including on process exit.
func (s updateSchedule) change(ctx context.Context, now time.Time, fn func(*scheduleState)) error {
	if err := os.MkdirAll(s.dir, 0750); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "auto-update.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil {
		return err
	}
	st, err := s.initialize(ctx, now)
	if err != nil {
		return err
	}
	old := st
	fn(&st)
	if old == st {
		return nil
	}
	return s.save(st)
}

func (s updateSchedule) set(ctx context.Context, enabled bool) error {
	now := time.Now()
	return s.change(ctx, now, func(st *scheduleState) {
		if st.Enabled != enabled {
			st.Enabled = enabled
			st.Next = firstCheck(now)
		}
	})
}

// ConfigureAutoUpdate preserves an existing host preference unless setup
// received an explicit --auto-update flag.
func ConfigureAutoUpdate(ctx context.Context, enabled, explicit bool) (bool, error) {
	if explicit {
		return enabled, dailyUpdates.set(ctx, enabled)
	}
	var current bool
	err := dailyUpdates.change(ctx, time.Now(), func(st *scheduleState) { current = st.Enabled })
	return current, err
}

func (s updateSchedule) tick(ctx context.Context, now time.Time, check func(context.Context) error) error {
	var claimed time.Time
	err := s.change(ctx, now, func(st *scheduleState) {
		if st.Enabled && !now.Before(st.Next) {
			claimed = checkTime(now.AddDate(0, 0, 1))
			st.Next = claimed
		}
	})
	if err != nil || claimed.IsZero() {
		return err
	}
	if err = check(ctx); err != nil {
		// Don't overwrite another instance's or an administrator's decision.
		retry := s.change(ctx, now, func(st *scheduleState) {
			if st.Enabled && st.Next.Equal(claimed) && now.Add(time.Hour).Before(st.Next) {
				st.Next = now.Add(time.Hour)
			}
		})
		return errors.Join(err, retry)
	}
	return nil
}

// AutoUpdate runs alongside the daemon, independently of Cloud. Only the
// installer needs a detached process so it can restart the daemon itself.
func (d *Daemon) AutoUpdate(ctx context.Context, latest func(context.Context) (string, error)) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		err := dailyUpdates.tick(ctx, time.Now(), func(ctx context.Context) error {
			return d.checkRelease(ctx, latest)
		})
		if err != nil && ctx.Err() == nil {
			d.log.Warn("automatic update check failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *Daemon) checkRelease(ctx context.Context, latest func(context.Context) (string, error)) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tag, err := latest(ctx)
	if err != nil {
		return err
	}
	if !releaseTag.MatchString(tag) || strings.Contains(tag, "-") {
		return errors.New("expected a stable release tag")
	}
	if Version == "dev" || !olderThan(Version, tag) {
		return nil
	}
	if dailyUpdates.status(ctx) != "on" {
		return nil
	}
	r := d.selfUpdate(ctx, hookapi.UpdateRequest{Version: tag})
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}
