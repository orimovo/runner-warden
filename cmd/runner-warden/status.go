package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/orimovo/runner-warden/internal/clikit"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/scheduler"
)

func statusCmd() *cobra.Command {
	var asJSON, once bool
	var every time.Duration
	c := &cobra.Command{
		Use:   "status",
		Short: "Watch lanes, jobs, runners and memory (--once or --json for a snapshot)",
		Long: "In a terminal, status refreshes a live table every --interval until Ctrl-C. " +
			"--once prints the table once (also the default when output is not a terminal); " +
			"--json prints one JSON snapshot.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := controlClient()
			if err != nil {
				return err
			}
			fetch := func(ctx context.Context) (daemon.StatusReport, error) {
				var rep daemon.StatusReport
				if err := cl.Status(ctx, &rep); err != nil {
					return rep, fmt.Errorf("daemon not reachable: %w", err)
				}
				return rep, nil
			}
			out := cmd.OutOrStdout()
			if asJSON || once || !isTTY(os.Stdout) {
				rep, err := fetch(cmd.Context())
				if err != nil {
					return err
				}
				if asJSON {
					e := json.NewEncoder(out)
					e.SetIndent("", "  ")
					return e.Encode(rep)
				}
				renderStatus(out, rep)
				return nil
			}
			return watchStatus(cmd.Context(), out, every, fetch)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print one JSON snapshot")
	c.Flags().BoolVar(&once, "once", false, "print the table once instead of watching")
	c.Flags().DurationVarP(&every, "interval", "n", 2*time.Second, "refresh interval while watching")
	return c
}

// watchStatus redraws the status table until ctx ends or Ctrl-C. A failed
// fetch is shown in place and retried; it does not end the watch.
func watchStatus(ctx context.Context, out io.Writer, every time.Duration, fetch func(context.Context) (daemon.StatusReport, error)) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if every < 200*time.Millisecond {
		every = 200 * time.Millisecond
	}
	// The alternate screen (as top and watch use) keeps frames out of the
	// scrollback; each frame overwrites the last in place.
	// Inside the menu's screen, draw there and leave it as it is.
	if !clikit.InScreen() {
		fmt.Fprint(out, "\x1b[?1049h\x1b[?25l")
		defer fmt.Fprint(out, "\x1b[?25h\x1b[?1049l")
	} else {
		fmt.Fprint(out, "\x1b[?25l")
		defer fmt.Fprint(out, "\x1b[?25h")
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "runner-warden status · %s · every %s · Ctrl-C to quit\n\n", time.Now().Format("15:04:05"), every)
		if rep, err := fetch(ctx); err != nil {
			fmt.Fprintf(&buf, "%v (retrying)\n", err)
		} else {
			renderStatus(&buf, rep)
		}
		w, h := termSize()
		_, _ = io.WriteString(out, frame(buf.String(), w, h))
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// termSize is the terminal's width and height, 0 when unknown.
var termSize = func() (int, int) {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0
	}
	return int(ws.Col), int(ws.Row)
}

// frame turns text into one in-place redraw: cursor home, every line cut to
// the width and cleared to its end, then the rest of the screen cleared.
// Lines past the height are dropped (a frame that scrolls would smear), with
// a note saying how many.
func frame(text string, width, height int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if height > 1 && len(lines) > height {
		hidden := len(lines) - height + 1
		lines = append(lines[:height-1], fmt.Sprintf("… %d more lines: enlarge the window, or use --once", hidden))
	}
	var b strings.Builder
	b.WriteString("\x1b[H")
	for i, l := range lines {
		if width > 0 {
			if r := []rune(l); len(r) > width {
				l = string(r[:width])
			}
		}
		b.WriteString(l)
		b.WriteString("\x1b[K")
		if i < len(lines)-1 {
			b.WriteString("\r\n")
		}
	}
	b.WriteString("\x1b[J")
	return b.String()
}

// machineOf names where a runner runs: its VM or remote host, else this host
// for Linux.
func machineOf(rep daemon.StatusReport, r daemon.RunnerStatus) string {
	if r.OS != "linux" || r.VM != "" {
		return dash(r.VM)
	}
	return dash(rep.Hostname)
}

// renderStatus prints the status tables. Lanes without jobs are summarised
// in one line so busy lanes stay readable.
// hostReserved is the RESERVED cell of a linked host: the memory its jobs
// hold of its memory_budget, or "-" when it has none.
func hostReserved(s scheduler.Status, name string) string {
	for _, u := range s.Hosts {
		if u.Name == name && u.Budget > 0 {
			return size(u.Reserved) + " of " + size(u.Budget)
		}
	}
	return "-"
}

// sharedLine is one [[shared_machine]]: slots in use and, per host, its
// runners and waiting jobs, e.g.
// "shared   kyles-pc 3 of 4 slots: kyles-pc-wsl 2 (5 waiting), kyles-pc 1 (1 waiting)".
func sharedLine(sm scheduler.SharedUsage) string {
	used := 0
	parts := make([]string, 0, len(sm.Members))
	for _, m := range sm.Members {
		used += m.Runners
		parts = append(parts, fmt.Sprintf("%s %d (%d waiting)", m.Name, m.Runners, m.Waiting))
	}
	return fmt.Sprintf("shared   %s %d of %d slots: %s", sm.Name, used, sm.Slots, strings.Join(parts, ", "))
}

func renderStatus(out io.Writer, rep daemon.StatusReport) {
	s := rep.Scheduler
	if rep.Starting != "" {
		fmt.Fprintf(out, "instance %s  prefix %s  host %s\n\nstarting: %s\n", rep.Instance, rep.Prefix, rep.HostID, rep.Starting)
		return
	}
	fmt.Fprintf(out, "instance %s  prefix %s  host %s", rep.Instance, rep.Prefix, rep.HostID)
	if s.Draining {
		fmt.Fprint(out, "  DRAINING")
	}
	fmt.Fprintf(out, "\nmemory   %s\n", memoryLine(s))
	if l := cpuLine(s); l != "" {
		fmt.Fprintf(out, "cpu      %s\n", l)
	}
	fmt.Fprintf(out, "jobs     %d held, %d parked · %d runners\n", s.Held, s.Parked, s.Runners)
	if cs := rep.ConfigSync; cs != nil && cs.Linked() {
		fmt.Fprintf(out, "config   %s\n", cs.Summary())
	}
	if l := rep.GitHubLink; l != nil && l.Linked {
		fmt.Fprintf(out, "github   linked as %s (config, ghcr.io images)\n", l.Login)
	}
	if l := rep.CloudLink; l != nil && l.Linked {
		fmt.Fprintf(out, "cloud    %s\n", cloudLine(*l))
	}

	busyOn := map[string]int{}
	machine := map[string]string{} // runner -> machine
	for _, r := range rep.Runners {
		m := machineOf(rep, r)
		machine[r.Name] = m
		if r.RunID != 0 {
			busyOn[m]++
		}
	}
	fmt.Fprintln(out)
	mw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(mw, "MACHINE\tKIND\tSTATE\tRESERVED\tJOBS")
	fmt.Fprintf(mw, "%s\t%s\t%s\t%s\t%d\n", dash(rep.Hostname), "this host", "up", size(s.Ledger.Reserved)+" of "+size(s.Ledger.Budget), busyOn[dash(rep.Hostname)])
	for _, h := range rep.LinuxHostNames {
		state := "reachable"
		if !rep.LinuxHosts[h] {
			state = "UNREACHABLE"
		}
		fmt.Fprintf(mw, "%s\t%s\t%s\t%s\t%d\n", h, "linux host", state, hostReserved(s, h), busyOn[h])
	}
	for _, h := range rep.MacHostNames {
		state := "reachable"
		if !rep.MacHosts[h] {
			state = "UNREACHABLE"
		} else if i := slices.IndexFunc(rep.MacDisks, func(d core.HostDisk) bool { return d.Host == h }); i >= 0 && rep.MacDisks[i].Paused != "" {
			state = "PAUSED (disk)"
		}
		fmt.Fprintf(mw, "%s\t%s\t%s\t%s\t%d\n", h, "macos host", state, "-", busyOn[h])
	}
	vms := rep.WindowsVMs
	if len(vms) == 0 { // daemon older than the client
		vms = slices.Sorted(maps.Keys(rep.VMsUp))
	}
	for _, vm := range vms {
		state, reserved := "stopped", "-"
		if mem, up := rep.VMsUp[vm]; up {
			state, reserved = "up", size(mem)
		}
		fmt.Fprintf(mw, "%s\t%s\t%s\t%s\t%d\n", vm, "windows vm", state, reserved, busyOn[vm])
	}
	for _, h := range slices.Sorted(maps.Keys(rep.WindowsHosts)) {
		state := "reachable"
		if !rep.WindowsHosts[h] {
			state = "UNREACHABLE"
		}
		fmt.Fprintf(mw, "%s\t%s\t%s\t%s\t%d\n", h, "windows host", state, "-", busyOn[h])
	}
	_ = mw.Flush()
	for _, sm := range s.Shared {
		fmt.Fprintln(out, sharedLine(sm))
	}

	idle := 0
	var busy []scheduler.LaneStatus
	for _, l := range s.Lanes {
		if len(l.Jobs) == 0 {
			idle++
			continue
		}
		busy = append(busy, l)
	}
	fmt.Fprintln(out)
	if len(busy) == 0 {
		fmt.Fprintf(out, "no jobs (%d idle lanes)\n", idle)
	} else {
		w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "LANE\tJOB\tSTATE\tCOST\tAGE\tMACHINE\tRUNNER")
		for _, l := range busy {
			for _, j := range l.Jobs {
				name := j.Repo + "/" + j.Workflow + " " + j.Name
				if j.Phantom {
					name = j.Repo + " (not yet known)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.Name, name, j.State, jobCost(j), j.Age.Truncate(time.Second), dash(machine[j.Runner]), dash(j.Runner))
			}
		}
		_ = w.Flush()
		if idle > 0 {
			fmt.Fprintf(out, "+ %d idle lanes\n", idle)
		}
	}

	if len(rep.Runners) > 0 {
		fmt.Fprintln(out)
		w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "RUNNER\tMACHINE\tTARGET\tOS\tSTATE\tMEM\tPEAK\tOOM\tUP")
		rs := append([]daemon.RunnerStatus(nil), rep.Runners...)
		sort.Slice(rs, func(i, j int) bool { return rs[i].Started.Before(rs[j].Started) })
		for _, r := range rs {
			state := "idle"
			if r.RunID != 0 {
				state = "busy"
			}
			if !r.Alive {
				state = "exited"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", r.Name, machineOf(rep, r), r.Target, r.OS, state,
				size(r.Mem), size(r.MemPeak), r.OOM, time.Since(r.Started).Truncate(time.Second))
		}
		_ = w.Flush()
	}
	if len(rep.AutoCaches) > 0 {
		var total int64
		for _, c := range rep.AutoCaches {
			total += c.Bytes
		}
		fmt.Fprintf(out, "\ncaches   %s (each machine keeps %s; least recently used go first)\n", size(total), size(rep.AutoCacheMax))
		w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "CACHE\tMACHINE\tSIZE\tLAST USED")
		for i, c := range rep.AutoCaches {
			if i == 8 {
				fmt.Fprintf(w, "… %d more\t\t\t\n", len(rep.AutoCaches)-i)
				break
			}
			used := "-"
			if !c.LastUsed.IsZero() {
				used = time.Since(c.LastUsed).Truncate(time.Minute).String() + " ago"
			}
			m := c.Machine
			if m == "" {
				m = dash(rep.Hostname)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", c.Scope, m, size(c.Bytes), used)
		}
		_ = w.Flush()
	}
	renderMacDisks(out, rep.MacDisks)
	renderRepairs(out, rep.Repairs, time.Now())
	if len(rep.Persistent) > 0 {
		fmt.Fprintln(out)
		w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "PERSISTENT\tMEM")
		for _, c := range rep.Persistent {
			fmt.Fprintf(w, "%s\t%s\n", c.Name, size(c.Mem))
		}
		_ = w.Flush()
	}
}

// renderMacDisks shows each Mac's guest and host free space separately, its
// tool cache against the budget, and VMs left for a person to delete.
func renderMacDisks(out io.Writer, ds []core.HostDisk) {
	shown := map[string]string{} // machine -> host its unused VMs were listed under
	for _, d := range ds {
		if d.CheckedAt.IsZero() && d.ToolCache < 0 && len(d.Unused) == 0 {
			continue
		}
		free := func(f, total, minimum int64) string {
			if f < 0 {
				return "unknown"
			}
			s := size(f) + " free of " + size(total)
			if minimum > 0 {
				s += " (min " + size(minimum) + ")"
			}
			return s
		}
		fmt.Fprintf(out, "\n%s (macos host)  guest disk %s; host disk %s\n", d.Host,
			free(d.GuestFree, d.GuestSize, d.MinGuestFree), free(d.HostFree, d.HostSize, d.MinHostFree))
		if d.Paused != "" {
			fmt.Fprintf(out, "  PAUSED: %s\n", d.Paused)
		}
		if d.ToolCache >= 0 {
			budget := "no budget"
			if d.ToolCacheMax > 0 {
				budget = "budget " + size(d.ToolCacheMax) + ", trimmed to " + size(d.ToolTarget)
			}
			fmt.Fprintf(out, "  tool cache %s (%s; least recently used go first)\n", size(d.ToolCache), budget)
			w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "  TOOL\tSIZE\tLAST USED\t")
			for _, t := range d.Tools {
				note := ""
				if t.PinnedBy != "" {
					note = "kept by " + t.PinnedBy
				} else if t.Pinned {
					note = "pinned"
				}
				fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", t.Name, size(t.Bytes), time.Since(t.LastUsed).Truncate(time.Minute).String()+" ago", note)
			}
			_ = w.Flush()
		}
		for _, t := range d.Evicted {
			fmt.Fprintf(out, "  removed %s (%s)\n", t.Name, size(t.Bytes))
		}
		if d.GuestCaches >= 0 {
			fmt.Fprintf(out, "  guest caches %s (Xcode DerivedData, simulators, Homebrew, SwiftPM, CocoaPods; rebuild on their own)\n", size(d.GuestCaches))
		}
		if d.AbandonedBytes > 0 {
			fmt.Fprintf(out, "  abandoned runner dirs %s (removed at the next check)\n", size(d.AbandonedBytes))
		}
		if d.Abandoned > 0 {
			fmt.Fprintf(out, "  %d abandoned runner dir(s) removed since start\n", d.Abandoned)
		}
		for _, v := range d.VMs {
			fmt.Fprintf(out, "  tart VM %s %s (runs jobs)\n", v.Name, size(v.Bytes))
		}
		if first, ok := shown[d.Machine]; ok && d.Machine != "" && len(d.Unused) > 0 {
			fmt.Fprintf(out, "  same Mac as %s: its unused VMs are listed there\n", first)
		} else if len(d.Unused) > 0 {
			shown[d.Machine] = d.Host
			fmt.Fprintln(out, "  not used by runner-warden (delete with runner-warden cleanup, or on the cloud's Storage page):")
			w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			for _, v := range d.Unused {
				fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", v.Name, v.Source, dash(v.State), size(v.Bytes), v.Comment)
			}
			_ = w.Flush()
		}
	}
}

func memoryLine(s scheduler.Status) string {
	u := s.Ledger
	line := fmt.Sprintf("%s reserved of %s, %s free", size(u.Reserved), size(u.Budget), size(u.Free))
	if u.External > 0 {
		line += fmt.Sprintf(", %s outside runners", size(u.External))
	}
	return line
}

// cpuLine summarises shared CPU and pinned cores, "" when neither is in use.
func cpuLine(s scheduler.Status) string {
	u := s.Ledger
	var parts []string
	if u.CPUBudget > 0 {
		parts = append(parts, fmt.Sprintf("%s of %s reserved, %s free", cpus(u.CPUReserved), cpus(u.CPUBudget), cpus(u.CPUBudget-u.CPUReserved)))
	}
	if u.TotalCores > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d cores pinned", u.PinnedCores, u.TotalCores))
	}
	return strings.Join(parts, " · ")
}

// cpus formats millicpus as logical CPUs ("4", "1.5").
func cpus(m int64) string { return strconv.FormatFloat(float64(m)/1000, 'f', -1, 64) }

// jobCost is the job's memory, plus its CPU or pinned cores.
func jobCost(j scheduler.JobStatus) string {
	switch {
	case j.Pinned > 0:
		return fmt.Sprintf("%s %dc", size(j.Cost), j.Pinned)
	case j.CPU > 0:
		return size(j.Cost) + " " + cpus(j.CPU) + "cpu"
	}
	return size(j.Cost)
}

func size(b int64) string {
	if b < 0 {
		return "-" + units.BytesSize(float64(-b))
	}
	return units.BytesSize(float64(b))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// renderRepairs lists the self-setup steps that are not done: running,
// waiting for the machine, or failed with the error and when it is retried.
// Steps that succeeded are left out.
func renderRepairs(out io.Writer, rs []core.Repair, now time.Time) {
	var open []core.Repair
	for _, r := range rs {
		if r.State != core.RepairOK {
			open = append(open, r)
		}
	}
	if len(open) == 0 {
		return
	}
	fmt.Fprintln(out)
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "SETUP\tMACHINE\tSTATE\tDETAIL")
	for _, r := range open {
		state, detail := r.State, r.Error
		switch r.State {
		case core.RepairFailed:
			state = "FAILED"
			if !r.NextTry.IsZero() {
				detail += " (retry in " + max(r.NextTry.Sub(now), 0).Truncate(time.Second).String() + ")"
			}
		case core.RepairPending:
			if detail == "" {
				detail = "waiting for the machine to answer"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Step, r.Machine, state, dash(detail))
	}
	_ = w.Flush()
}
