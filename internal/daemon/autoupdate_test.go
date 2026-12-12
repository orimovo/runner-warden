package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateMigration(t *testing.T) {
	for _, tc := range []struct {
		name, show, want string
		disable          bool
	}{
		{"fresh", "LoadState=not-found", "on", false},
		{"disabled", "LoadState=loaded\nUnitFileState=disabled\nActiveState=inactive", "off", false},
		{"enabled", "LoadState=loaded\nUnitFileState=enabled\nActiveState=active", "on", true},
		{"masked", "LoadState=masked", "off", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			s := updateSchedule{dir: t.TempDir(), systemctl: func(_ context.Context, args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args, " "))
				return []byte(tc.show), nil
			}}
			ctx := t.Context()
			now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
			if err := s.tick(ctx, now, nil); err != nil {
				t.Fatal(err)
			}
			if s.status(ctx) != tc.want {
				t.Fatal(s.status(ctx))
			}
			st, err := s.load()
			if err != nil || st.Next.Day() != 12 || st.Next.Hour() < 4 || st.Next.Hour() >= 6 {
				t.Fatal(st, err)
			}
			if err := s.set(ctx, false); err != nil || s.status(ctx) != "off" {
				t.Fatal(err)
			}
			if err := s.set(ctx, true); err != nil || s.status(ctx) != "on" {
				t.Fatal(err)
			}
			want := []string{"show --property=LoadState,UnitFileState,ActiveState runner-warden-update.timer"}
			if tc.disable {
				want = append(want, "disable --now runner-warden-update.timer")
			}
			if !slices.Equal(calls, want) {
				t.Fatal(calls)
			}
		})
	}
}

func TestMigrationFailureBlocksChecks(t *testing.T) {
	ctx := t.Context()
	fail := true
	s := updateSchedule{dir: t.TempDir(), systemctl: func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "show" {
			return []byte("LoadState=loaded\nUnitFileState=enabled"), nil
		}
		if fail {
			return nil, errors.New("busy")
		}
		return nil, nil
	}}
	now := time.Now()
	if s.tick(ctx, now, nil) == nil || s.status(ctx) != "unavailable" {
		t.Fatal("legacy timer still running")
	}
	fail = false
	if err := s.tick(ctx, now, nil); err != nil || s.status(ctx) != "on" {
		t.Fatal("migration did not resume", err)
	}
}

func TestDailyCheckSharedAcrossRestartsAndInstances(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	s := updateSchedule{dir: t.TempDir()}
	if err := s.save(scheduleState{Enabled: true, Next: now.Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var checks atomic.Int32
	check := func(context.Context) error { checks.Add(1); return nil }
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			other := updateSchedule{dir: s.dir}
			if err := other.tick(ctx, now, check); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if checks.Load() != 1 {
		t.Fatal(checks.Load())
	}
	st, err := s.load()
	if err != nil || !st.Next.After(now) || st.Next.Day() != now.AddDate(0, 0, 1).Day() {
		t.Fatal(st, err)
	}
	if err = s.tick(ctx, st.Next, func(context.Context) error { return errors.New("offline") }); err == nil {
		t.Fatal("missing error")
	}
	retry, err := s.load()
	if err != nil || !retry.Next.Equal(st.Next.Add(time.Hour)) {
		t.Fatal(retry, err)
	}
	if err = s.set(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err = s.tick(ctx, retry.Next, check); err != nil || checks.Load() != 1 {
		t.Fatal("disabled schedule ran", err)
	}
}

func TestBuiltinUpdaterUsesVerifiedInstaller(t *testing.T) {
	old, version, run := dailyUpdates, Version, runUnit
	t.Cleanup(func() { dailyUpdates, Version, runUnit = old, version, run })
	dailyUpdates = updateSchedule{dir: t.TempDir()}
	if err := dailyUpdates.save(scheduleState{Enabled: true, Next: time.Now()}); err != nil {
		t.Fatal(err)
	}
	Version = "1.2.3"
	var got []string
	runUnit = func(_ context.Context, args ...string) ([]byte, error) { got = args; return nil, nil }
	d := &Daemon{log: slog.New(slog.DiscardHandler)}
	for _, tag := range []string{"v1.2.2", "v1.2.3", "v1.2.4-rc.1", "invalid", "v1.2.4"} {
		err := d.checkRelease(t.Context(), func(context.Context) (string, error) { return tag, nil })
		bad := tag == "invalid" || strings.Contains(tag, "-")
		if bad != (err != nil) {
			t.Fatal(tag, err)
		}
		if tag != "v1.2.4" && got != nil {
			t.Fatal("unexpected install", tag)
		}
	}
	if !slices.Equal(got[len(got)-4:], []string{"update", "--yes", "--version", "v1.2.4"}) {
		t.Fatal(got)
	}
	if _, err := ConfigureAutoUpdate(t.Context(), false, true); err != nil {
		t.Fatal(err)
	}
	if on, err := ConfigureAutoUpdate(t.Context(), true, false); err != nil || on {
		t.Fatal("setup overwrote opt-out", err)
	}
}

func TestScheduleSaveCleansUpAfterFailedRename(t *testing.T) {
	s := updateSchedule{dir: t.TempDir()}
	// A directory at the destination prevents replacing it with a file.
	if err := os.Mkdir(filepath.Join(s.dir, "auto-update.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.save(scheduleState{Enabled: true}); err == nil {
		t.Fatal("expected rename to fail")
	}
	files, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name() != "auto-update.json" {
		t.Fatalf("unexpected files after failed save: %v", files)
	}
}
