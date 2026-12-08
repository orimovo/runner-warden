package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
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
		{clikit.Item{Label: "Update", Hint: "install the latest release", Command: "runner-warden update"}, []string{"update"}},
		{clikit.Item{Label: "Check", Hint: "health of the service, Docker and disk", Command: "runner-warden check"}, []string{"check"}},
		{clikit.Item{Label: "About", Hint: "version, licence, credits", Command: "runner-warden about"}, []string{"about"}},
	}
}

// runMenu is what runner-warden does with no arguments: the menu on a
// terminal, the help otherwise.
func runMenu(root *cobra.Command) error {
	if !ui.Interactive {
		return root.Help()
	}
	status, rep := menuStatus()
	clikit.Header(ui, product(), status)
	items := menuItems()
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
	i, err := clikit.Select(ui, "What do you want to do?", rows)
	if errors.Is(err, clikit.ErrCancelled) {
		return exitCode(130)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(ui.Out)
	root.SetArgs(items[i].args)
	return root.Execute()
}

// menuStatus is the header's second line, from a quick status call. The
// menu still opens when the service is down.
func menuStatus() (string, *daemon.StatusReport) {
	cl, err := controlClient()
	if err != nil {
		return ui.Paint(clikit.Palette.Muted, err.Error()), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var rep daemon.StatusReport
	if err := cl.Status(ctx, &rep); err != nil {
		return ui.Paint(clikit.Palette.Warn, "the service is not answering"), nil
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
