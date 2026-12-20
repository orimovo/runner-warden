package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/scheduler"
)

func TestRenderStatusFoldsIdleLanes(t *testing.T) {
	rep := daemon.StatusReport{Scheduler: scheduler.Status{Lanes: []scheduler.LaneStatus{
		{Name: "acme/linux/l1", Jobs: []scheduler.JobStatus{{Repo: "app", Workflow: "ci.yml", Name: "build", State: "running", Runner: "r-1"}}},
		{Name: "acme/linux/l2"},
		{Name: "acme/windows/l1"},
	}}}
	var b bytes.Buffer
	renderStatus(&b, rep)
	out := b.String()
	if !strings.Contains(out, "acme/linux/l1") || !strings.Contains(out, "r-1") {
		t.Fatal("busy lane and its runner must be listed")
	}
	if strings.Contains(out, "acme/linux/l2") || strings.Contains(out, "acme/windows/l1") {
		t.Fatal("idle lanes must be summarised, not listed one by one")
	}
}

func TestWatchStatusRetriesAndStopsOnCancel(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	fetch := func(context.Context) (daemon.StatusReport, error) {
		if calls.Add(1) >= 3 {
			cancel()
		}
		return daemon.StatusReport{}, errors.New("down")
	}
	done := make(chan error, 1)
	go func() { done <- watchStatus(ctx, &bytes.Buffer{}, time.Millisecond, fetch) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancel must end the watch cleanly: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop")
	}
	if calls.Load() < 3 {
		t.Fatalf("a failed fetch must not end the watch (calls=%d)", calls.Load())
	}
}

func TestFrameRedrawsInPlace(t *testing.T) {
	f := frame("a\nbbbbbb\nc\nd\ne\n", 4, 3)
	if !strings.HasPrefix(f, "\x1b[H") || !strings.HasSuffix(f, "\x1b[J") || strings.Contains(f, "\x1b[2J") {
		t.Fatalf("frame must home and clear below, never clear the whole screen: %q", f)
	}
	if strings.Contains(f, "bbbbb") {
		t.Fatal("lines must be cut to the width, or they wrap and scroll")
	}
	if strings.Count(f, "\r\n") != 2 || strings.Contains(f, "\nd") {
		t.Fatalf("frame must fit the height: %q", f)
	}
}

func TestRenderStatusShowsMachines(t *testing.T) {
	rep := daemon.StatusReport{
		Hostname:       "box",
		VMsUp:          map[string]int64{"build": 8 << 30},
		WindowsVMs:     []string{"build", "spare"},
		WindowsHosts:   map[string]bool{"pc": true},
		LinuxHosts:     map[string]bool{"pc-wsl": true},
		LinuxHostNames: []string{"pc-wsl"},
		MacHosts:       map[string]bool{"mac": false},
		MacHostNames:   []string{"mac"},
		Runners: []daemon.RunnerStatus{
			{Name: "r-lin", OS: "linux", RunID: 1, Alive: true},
			{Name: "r-win", OS: "windows", VM: "pc", RunID: 2, Alive: true},
			{Name: "r-wsl", OS: "linux", VM: "pc-wsl", RunID: 3, Alive: true},
		},
		Scheduler: scheduler.Status{Lanes: []scheduler.LaneStatus{
			{Name: "o/windows/l1", Jobs: []scheduler.JobStatus{{Repo: "app", Name: "w", Runner: "r-win"}}},
			{Name: "o/linux/l2", Jobs: []scheduler.JobStatus{{Repo: "app", Name: "l", Runner: "r-wsl"}}},
		}},
	}
	var b bytes.Buffer
	renderStatus(&b, rep)
	out := b.String()
	for _, want := range []string{"MACHINE", "box", "build", "spare", "pc", "linux host", "macos host", "UNREACHABLE"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	var jobLine, wslLine string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "o/windows/l1") {
			jobLine = l
		}
		if strings.HasPrefix(l, "o/linux/l2") {
			wslLine = l
		}
	}
	if !strings.Contains(jobLine, " pc ") || !strings.Contains(wslLine, " pc-wsl ") {
		t.Fatalf("job rows must name the machine their runner is on: %q %q", jobLine, wslLine)
	}
}

func TestRenderStatusShowsMacDisks(t *testing.T) {
	now := time.Now()
	rep := daemon.StatusReport{
		MacHosts:     map[string]bool{"mac": true},
		MacHostNames: []string{"mac"},
		MacDisks: []core.HostDisk{{
			Host: "mac", CheckedAt: now, GuestFree: 3 << 30, GuestSize: 100 << 30, MinGuestFree: 10 << 30,
			HostFree: 80 << 30, HostSize: 500 << 30, MinHostFree: 20 << 30,
			Paused:    "guest disk runner-xcode has 3.0 GiB free, needs 10.0 GiB",
			ToolCache: 8 << 30, ToolCacheMax: 10 << 30, ToolTarget: 8 << 30,
			Tools: []core.ToolVersion{
				{Name: "flutter/3.24.0-stable", Bytes: 4 << 30, LastUsed: now.Add(-time.Hour)},
				{Name: "flutter/custom-3.47.6", Bytes: 4 << 30, LastUsed: now.Add(-48 * time.Hour), Pinned: true},
			},
			Evicted: []core.ToolVersion{{Name: "flutter/3.19.6-stable", Bytes: 4 << 30}},
			Unused:  []core.TartVM{{Name: "runner-base", Source: "local", State: "stopped", Bytes: 7_500_000_000, Comment: "stopped and not configured here"}},
		}},
	}
	var b bytes.Buffer
	renderStatus(&b, rep)
	out := b.String()
	for _, want := range []string{"PAUSED (disk)", "guest disk 3GiB free of 100GiB (min 10GiB); host disk 80GiB free of 500GiB (min 20GiB)",
		"PAUSED: guest disk", "budget 10GiB, trimmed to 8GiB", "pinned", "removed flutter/3.19.6-stable", "runner-base"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	// An unused VM points at cleanup, not at deleting it by hand.
	if strings.Contains(out, "by hand") || !strings.Contains(out, "runner-warden cleanup") {
		t.Fatalf("unused VMs must point at cleanup:\n%s", out)
	}
}

func TestRenderCleanup(t *testing.T) {
	var b bytes.Buffer
	renderCleanup(&b, cleanupView{HostCleanup: core.HostCleanup{Host: "mac", DryRun: true,
		Before: core.HostDisk{CheckedAt: time.Now(), GuestFree: 3 << 30, HostFree: 80 << 30, ToolCache: 12 << 30},
		After:  core.HostDisk{CheckedAt: time.Now(), GuestFree: 3 << 30, HostFree: 80 << 30, ToolCache: 12 << 30},
		Tools:  []core.ToolVersion{{Name: "flutter/3.19.6-stable", Bytes: 4 << 30, LastUsed: time.Now()}}}})
	renderCleanup(&b, cleanupView{HostCleanup: core.HostCleanup{Host: "mac2", Error: "a job is running on it"}})
	out := b.String()
	for _, want := range []string{"guest disk free  3GiB -> 3GiB", "host disk free   80GiB -> 80GiB", "would remove tool flutter/3.19.6-stable", "would clear", "mac2:\n  not run: a job is running"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMacDisksListUnusedVMsOncePerMac(t *testing.T) {
	vm := []core.TartVM{{Name: "runner-base", Source: "local", State: "stopped", Bytes: 1 << 30}}
	var b bytes.Buffer
	renderMacDisks(&b, []core.HostDisk{
		{Host: "kyle-mac", Machine: "mac:22", CheckedAt: time.Now(), ToolCache: -1, Unused: vm},
		{Host: "mac-kscript", Machine: "mac:22", CheckedAt: time.Now(), ToolCache: -1, Unused: vm},
	})
	out := b.String()
	if strings.Count(out, "runner-base") != 1 || !strings.Contains(out, "same Mac as kyle-mac") {
		t.Fatalf("%s", out)
	}
}

func TestRenderStatusWhileStarting(t *testing.T) {
	var b strings.Builder
	renderStatus(&b, daemon.StatusReport{Instance: "home-ci", Starting: "preparing backends and probing linked hosts"})
	if !strings.Contains(b.String(), "starting: preparing backends") || strings.Contains(b.String(), "MACHINE") {
		t.Fatalf("%s", b.String())
	}
}

// Steps not done are listed with their error; finished ones are left out.
func TestRenderRepairsListsOnlyOpenSteps(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var b bytes.Buffer
	renderRepairs(&b, []core.Repair{
		{Machine: "upcloud-win-1", OS: core.Windows, Step: core.StepHostSetup, State: core.RepairFailed, Error: "baseline: exit 1", NextTry: now.Add(time.Minute)},
		{Machine: "mac-ci-1", OS: core.MacOS, Step: core.StepMacSetup, State: core.RepairOK},
		{Machine: "kyles-pc", OS: core.Windows, Step: core.StepPackages, State: core.RepairPending},
	}, now)
	out := b.String()
	if !strings.Contains(out, "upcloud-win-1") || !strings.Contains(out, "baseline: exit 1") || !strings.Contains(out, "kyles-pc") {
		t.Fatalf("open steps and their errors are listed:\n%s", out)
	}
	if strings.Contains(out, "mac-ci-1") {
		t.Fatalf("a finished step is not listed:\n%s", out)
	}
	b.Reset()
	renderRepairs(&b, []core.Repair{{Machine: "m", State: core.RepairOK}}, now)
	if b.Len() != 0 {
		t.Fatal("nothing open, nothing shown")
	}
}
