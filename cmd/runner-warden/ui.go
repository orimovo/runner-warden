package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/daemon"
)

// The look follows the orimovo CLI standard (orimovo/standards, cli/):
// internal/clikit is a synced copy of its Go kit.

var plainFlag, noColorFlag bool

// ui is how this run may draw: colour, redraws, prompts. Built once in
// PersistentPreRun, after flags are parsed.
var ui = clikit.Detect(os.Stdin, os.Stdout, clikit.Options{})

func initUI() {
	ui = clikit.Detect(os.Stdin, os.Stdout, clikit.Options{NoColor: noColorFlag, Plain: plainFlag})
}

func product() clikit.Product {
	return clikit.Product{
		Name:    "runner-warden",
		Version: strings.TrimPrefix(version, "v"),
		Tagline: "Self-hosted GitHub Actions runners on Linux, Mac and Windows",
		Logo:    "runner-warden",
	}
}

// menuItem is a menu row and the command line it stands for.
type menuItem struct {
	clikit.Item
	args []string
}

func menuItems() []menuItem {
	return []menuItem{
		{clikit.Item{Label: "Status", Hint: "live view of hosts, runners and jobs", Command: "runner-warden status"}, []string{"status"}},
		{clikit.Item{Label: "Logs", Hint: "follow the service log", Command: "runner-warden logs -f"}, []string{"logs", "-f"}},
		{clikit.Item{Label: "Clean up disk", Hint: "free space on every host", Command: "runner-warden cleanup"}, []string{"cleanup"}},
		{clikit.Item{Label: "Dependencies", Hint: "images, caches and tools shared across repos", Command: "runner-warden deps"}, []string{"deps"}},
		{clikit.Item{Label: "Drain", Hint: "stop taking new jobs (running jobs finish)", Command: "runner-warden drain"}, []string{"drain"}},
		{clikit.Item{Label: "Resume", Hint: "take jobs again after a drain", Command: "runner-warden drain --off"}, []string{"drain", "--off"}},
		{clikit.Item{Label: "Link GitHub", Hint: "sign in once: config from a repo, private ghcr.io images", Command: "runner-warden config source"}, []string{"config", "source"}},
		{clikit.Item{Label: "Cloud", Hint: "link this host to the runner-warden Cloud dashboard", Command: "runner-warden cloud"}, []string{"cloud"}},
		{clikit.Item{Label: "Update", Hint: "install the latest release", Command: "runner-warden update"}, []string{"update"}},
		{clikit.Item{Label: "Doctor", Hint: "check everything, say what's wrong and how to fix it", Command: "runner-warden doctor"}, []string{"doctor"}},
		{clikit.Item{Label: "About", Hint: "version, licence, credits", Command: "runner-warden about"}, []string{"about"}},
	}
}

// runMenu is what runner-warden does with no arguments: on a terminal, a
// full-screen menu that runs each choice inside it and comes back; the help
// otherwise.
func runMenu(root *cobra.Command) error {
	if !ui.Interactive {
		return root.Help()
	}
	// Sort out access to the service first: it may ask for a password once,
	// or run this again under the control group.
	if _, err := controlClient(); err != nil {
		fmt.Fprintf(ui.Out, "  %s %v\n", ui.Mark("warn"), err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	sc, err := clikit.OpenScreen(ui)
	if err != nil {
		return err
	}
	defer sc.Close()
	ran := false
	for {
		status, rep := menuStatus()
		items := menuItems()
		if cs := configSyncOf(rep); cs != nil && cs.Linked() {
			for i := range items {
				if items[i].Label == "Link GitHub" {
					items[i].Hint = cs.Repo + "/" + cs.Path
					if l := rep.GitHubLink; l != nil && l.Linked {
						items[i].Hint = "as " + l.Login + " · " + items[i].Hint
					}
					if bad := cs.Result == configsync.ResultRejected || cs.Result == configsync.ResultRolledBack || cs.Result == configsync.ResultError; bad {
						items[i].Hint = ui.Paint(clikit.Palette.Warn, items[i].Hint+": "+cs.Result)
					}
				}
			}
		}
		if l := cloudLinkOf(rep); l != nil && l.Linked {
			for i := range items {
				if items[i].Label == "Cloud" {
					items[i].Hint = cloudLine(*l)
					if !l.Connected || l.Revoked != "" {
						items[i].Hint = ui.Paint(clikit.Palette.Warn, items[i].Hint)
					}
				}
			}
		}
		if rep == nil {
			// The service is down or out of reach: say so on the row that
			// finds out why, and start there.
			for i := range items {
				if items[i].Label == "Doctor" {
					items[i].Hint = ui.Paint(clikit.Palette.Warn, "the service isn't answering: start here")
					items = append([]menuItem{items[i]}, append(items[:i:i], items[i+1:]...)...)
					break
				}
			}
		}
		if rep != nil && rep.Version != "" && rep.Version != version {
			for i := range items {
				if items[i].Label == "Update" {
					items[i].Hint = ui.Paint(clikit.Palette.Warn, "the service runs "+rep.Version+", this CLI is "+version)
				}
			}
		}
		rows := make([]clikit.Item, len(items))
		for i, it := range items {
			rows[i] = it.Item
		}
		header := func(compact bool) []string { return clikit.HeaderLines(ui, product(), status, compact) }
		i, err := sc.Menu(header, "What do you want to do?", rows)
		if errors.Is(err, clikit.ErrCancelled) {
			if ran {
				return nil
			}
			return exitCode(130)
		}
		if err != nil {
			return err
		}
		ran = true
		back, err := sc.Run(exec.Command(exe, childArgs(items[i].args)...)) //nolint:gosec // this binary, with a menu row's fixed arguments
		if err != nil || !back {
			return err
		}
	}
}

// childArgs passes the global flags this run was given on to a command the
// menu runs.
func childArgs(args []string) []string {
	out := slices.Clone(args)
	if instanceFlag != "" {
		out = append(out, "--instance", instanceFlag)
	}
	if noColorFlag {
		out = append(out, "--no-color")
	}
	return out
}

// menuStatus is the header's second line, from a quick status call. The
// menu still opens when the service is down.
func menuStatus() (string, *daemon.StatusReport) {
	cl, err := controlClient()
	if err != nil {
		return ui.Paint(clikit.Palette.Warn, err.Error()), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var rep daemon.StatusReport
	if err := cl.Status(ctx, &rep); err != nil {
		if inst, ierr := resolveInstance(); ierr == nil {
			if _, serr := os.Stat(config.SocketPath(inst)); serr != nil {
				return ui.Paint(clikit.Palette.Danger, "runner-warden@"+inst+" is down: its control socket is missing"), nil
			}
		}
		return ui.Paint(clikit.Palette.Warn, "the service is not answering: "+err.Error()), nil
	}
	if rep.Starting != "" {
		return ui.Paint(clikit.Palette.Accent, rep.Instance) + "  " + ui.Paint(clikit.Palette.Warn, "starting: "+rep.Starting), &rep
	}
	hosts := 1 + len(rep.LinuxHostNames) + len(rep.MacHostNames) + len(rep.WindowsHosts)
	running := 0
	for _, r := range rep.Runners {
		if r.RunID != 0 {
			running++
		}
	}
	s := ui.Paint(clikit.Palette.Accent, rep.Instance) + fmt.Sprintf("  %s  %s", plural(hosts, "host"), plural(running, "job")+" running")
	if rep.Scheduler.Draining {
		s += "  " + ui.Paint(clikit.Palette.Warn, "draining")
	}
	return s, &rep
}

func cloudLinkOf(rep *daemon.StatusReport) *cloudlink.Info {
	if rep == nil {
		return nil
	}
	return rep.CloudLink
}

func configSyncOf(rep *daemon.StatusReport) *configsync.Status {
	if rep == nil {
		return nil
	}
	return rep.ConfigSync
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func aboutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "about",
		Short: "Show the version, where things are, the licence and credits",
		RunE: func(_ *cobra.Command, _ []string) error {
			showAbout()
			return nil
		},
	}
}

func showAbout() {
	built := runtime.GOOS + "/" + runtime.GOARCH
	if date != "" {
		built += ", built " + strings.SplitN(date, "T", 2)[0]
	}
	if commit != "" {
		built += " from " + shortCommit(commit)
	}
	exe, _ := os.Executable()
	facts := []clikit.Fact{{Label: "Build", Value: built}, {Label: "CLI", Value: tildeHome(exe)}}
	if s, rep := menuStatus(); rep != nil {
		facts = append(facts, clikit.Fact{Label: "Service", Value: rep.Instance + " " + rep.Version})
	} else {
		facts = append(facts, clikit.Fact{Label: "Service", Value: s})
	}
	facts = append(facts, clikit.Fact{Label: "Licence", Value: "Apache-2.0"}, clikit.Fact{Label: "Source", Value: "github.com/orimovo/runner-warden"})
	clikit.About(ui, product(), facts)
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

func tildeHome(p string) string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" && strings.HasPrefix(p, u.HomeDir+"/") {
		return "~" + strings.TrimPrefix(p, u.HomeDir)
	}
	return p
}
