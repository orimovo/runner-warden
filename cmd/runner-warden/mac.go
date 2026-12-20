package main

import (
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

func macCmd() *cobra.Command {
	c := &cobra.Command{Use: "mac", Short: "macOS hosts: disk cleanup (runner-warden cleanup covers every host)"}
	var dry bool
	var wait time.Duration
	cl := &cobra.Command{
		Use:   "cleanup [host]",
		Short: "Run a Mac's disk cleanup now and show free space before and after",
		Long: "Holds the Mac's slot (waiting up to --wait for a running job), removes abandoned runner dirs, " +
			"clears the guest's rebuildable caches (Xcode DerivedData, simulator, Homebrew, SwiftPM, CocoaPods) " +
			"and trims the tool cache to tool_cache_target, never touching pinned tools. Guest and host free " +
			"space are shown before and after. Tart VMs and images are only listed, never deleted. " +
			"Watch the automatic runs with `runner-warden logs -f --grep 'mac '`.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := controlClient()
			if err != nil {
				return err
			}
			req := hookapi.MacCleanupRequest{DryRun: dry, WaitSeconds: int(wait / time.Second)}
			if len(args) == 1 {
				req.Host = args[0]
			}
			if wait > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "waiting up to %s for a running job to finish…\n", wait)
			}
			resp, err := cli.MacCleanup(cmd.Context(), req)
			if err != nil {
				return err
			}
			if resp.Error != "" {
				return fmt.Errorf("%s", resp.Error)
			}
			failed := false
			shown := map[string]string{}
			for _, hc := range resp.Hosts {
				h := cleanupView{HostCleanup: hc}
				if first, ok := shown[h.After.Machine]; ok && h.After.Machine != "" {
					h.After.Unused, h.SameMacAs = nil, first
				} else {
					shown[h.After.Machine] = h.Host
				}
				renderCleanup(cmd.OutOrStdout(), h)
				failed = failed || h.Error != ""
			}
			if failed {
				return fmt.Errorf("cleanup did not finish on every host")
			}
			return nil
		},
	}
	cl.Flags().BoolVar(&dry, "dry-run", false, "only show what would be removed")
	cl.Flags().DurationVar(&wait, "wait", 0, "how long to wait for a running job to finish (e.g. 30m)")
	c.AddCommand(cl)
	return c
}

// cleanupView is one host's cleanup as printed.
type cleanupView struct {
	core.HostCleanup
	SameMacAs string // its unused VMs were printed under this host
}

func renderCleanup(out io.Writer, r cleanupView) {
	verb := "removed"
	if r.DryRun {
		verb = "would remove"
	}
	fmt.Fprintf(out, "%s:\n", r.Host)
	if r.Error != "" && r.Before.CheckedAt.IsZero() {
		fmt.Fprintf(out, "  not run: %s\n", r.Error)
		return
	}
	free := func(f int64) string {
		if f < 0 {
			return "unknown"
		}
		return size(f)
	}
	fmt.Fprintf(out, "  guest disk free  %s -> %s\n", free(r.Before.GuestFree), free(r.After.GuestFree))
	fmt.Fprintf(out, "  host disk free   %s -> %s\n", free(r.Before.HostFree), free(r.After.HostFree))
	if r.Before.ToolCache >= 0 || r.After.ToolCache >= 0 {
		fmt.Fprintf(out, "  tool cache       %s -> %s\n", free(r.Before.ToolCache), free(r.After.ToolCache))
	}
	switch {
	case r.DryRun:
		fmt.Fprintln(out, "  would clear the guest's rebuildable caches")
	case r.CachesCleared:
		fmt.Fprintln(out, "  cleared the guest's rebuildable caches")
	}
	for _, t := range r.Tools {
		fmt.Fprintf(out, "  %s tool %s (%s, last used %s)\n", verb, t.Name, size(t.Bytes), t.LastUsed.Format("2006-01-02"))
	}
	if len(r.Tools) == 0 {
		fmt.Fprintln(out, "  no tools to remove (under target, pinned, or no tool_cache_max)")
	}
	for _, d := range r.Abandoned {
		fmt.Fprintf(out, "  %s abandoned runner dir %s\n", verb, d)
	}
	if r.After.Paused != "" {
		fmt.Fprintf(out, "  STILL PAUSED: %s\n", r.After.Paused)
	}
	if r.SameMacAs != "" {
		fmt.Fprintf(out, "  same Mac as %s: its unused VMs are listed there\n", r.SameMacAs)
	}
	for _, v := range r.After.Unused {
		fmt.Fprintf(out, "  not used by runner-warden: %s %s %s, %s (delete it with runner-warden cleanup or on the cloud's Storage page)\n", v.Name, v.Source, v.State, size(v.Bytes))
	}
	if r.Error != "" {
		fmt.Fprintf(out, "  error: %s\n", r.Error)
	}
}
