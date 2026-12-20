package winvm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

// A repo's tools.windows installs the named packages before its runner
// starts: only those, cached for a while, unknown names skipped, and
// on_demand ones never by the background loop.
func TestRepoToolsInstallBeforeJob(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.Packages = []config.WindowsPackage{
		{ID: "Git.Git"},
		{ID: "Python.Python.3.12", Name: "python", OnDemand: true},
		{ID: "Kitware.CMake", OnDemand: true},
	}
	now := time.Now()
	f.pool.now = func() time.Time { return now }
	f.setUp("pc", now)
	var scripts []string
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "Invoke-Winget @('list'") {
			scripts = append(scripts, s)
			var out []string
			for _, id := range []string{"Git.Git", "Python.Python.3.12", "Kitware.CMake"} {
				if strings.Contains(s, "id = '"+id+"'") {
					out = append(out, "installed "+id)
				}
			}
			return strings.Join(out, "\n"), "", 0, nil
		}
		return defaultGuest(s)
	}
	ctx := context.Background()
	if _, err := f.pool.EnsurePackages(ctx, "pc"); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != 1 || strings.Contains(scripts[0], "Python") || strings.Contains(scripts[0], "CMake") {
		t.Fatal("the background set leaves on_demand packages out")
	}
	v := f.pool.vms["pc"]
	f.pool.ensureTools(ctx, v, []string{"python", "nope"})
	if len(scripts) != 2 || !strings.Contains(scripts[1], "Python.Python.3.12") || strings.Contains(scripts[1], "CMake") || strings.Contains(scripts[1], "Git.Git") {
		t.Fatalf("only the named package: %q", scripts[len(scripts)-1])
	}
	f.pool.ensureTools(ctx, v, []string{"python"})
	if len(scripts) != 2 {
		t.Fatal("found or installed recently: not checked again")
	}
	now = now.Add(packagesVerifyEvery)
	f.pool.ensureTools(ctx, v, []string{"python"})
	if len(scripts) != 3 {
		t.Fatal("checked again after a while")
	}
}

func TestRepoToolFailureIsRetriedAtNextJob(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.Packages = []config.WindowsPackage{{ID: "Kitware.CMake", OnDemand: true}}
	f.setUp("pc", time.Now())
	runs := 0
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "Invoke-Winget @('list'") {
			runs++
			return "failed Kitware.CMake -1\n", "", 0, nil
		}
		return defaultGuest(s)
	}
	v := f.pool.vms["pc"]
	f.pool.ensureTools(context.Background(), v, []string{"Kitware.CMake"})
	f.pool.ensureTools(context.Background(), v, []string{"Kitware.CMake"})
	if runs != 2 {
		t.Fatalf("a failed tool is tried again: %d", runs)
	}
}

func TestRepoToolsAreGuarded(t *testing.T) {
	f := newHostFixture(t)
	f.pool.cfg.Windows.Packages = []config.WindowsPackage{{ID: "Kitware.CMake", OnDemand: true}}
	f.setUp("pc", time.Now())
	runs := 0
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "Invoke-Winget @('list'") {
			runs++
			return "installed Kitware.CMake\n", "", 0, nil
		}
		return defaultGuest(s)
	}
	refuse := true
	f.pool.SetGuard(func(string) (func(), error) {
		if refuse {
			return nil, errors.New("restarting")
		}
		return func() {}, nil
	})
	v := f.pool.vms["pc"]
	f.pool.ensureTools(context.Background(), v, []string{"Kitware.CMake"})
	if runs != 0 {
		t.Fatal("no install while a restart waits")
	}
	refuse = false
	f.pool.ensureTools(context.Background(), v, []string{"Kitware.CMake"})
	if runs != 1 {
		t.Fatalf("installed once the restart is done: %d", runs)
	}
}
