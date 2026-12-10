package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/ghlink"
)

// level is how a doctor finding reads: fine, worth knowing, worth fixing,
// or broken.
type level int

const (
	lvOK level = iota
	lvInfo
	lvWarn
	lvFail
)

func (l level) String() string {
	return [...]string{"ok", "info", "warn", "fail"}[l]
}

// MarshalText makes --json say "ok", "info", "warn" or "fail".
func (l level) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

// doctorFix is what to do about a finding. With argv the doctor can run it
// itself after asking; without, it is advice for the person.
type doctorFix struct {
	Text    string `json:"text"`
	Command string `json:"command"`
	Root    bool   `json:"needs_root,omitempty"`
	// Stops is set when the step stops or replaces something running, so
	// the question defaults to no.
	Stops bool     `json:"stops_something,omitempty"`
	argv  []string // nil: the person runs Command themselves
}

// finding is one thing the doctor checked.
type finding struct {
	Section string     `json:"section"`
	Name    string     `json:"name"`
	Level   level      `json:"level"`
	Detail  string     `json:"detail,omitempty"`
	More    []string   `json:"more,omitempty"` // extra lines: log lines, a diff
	Fix     *doctorFix `json:"fix,omitempty"`
}

// sections in the order they are shown.
var sections = []string{"Service", "Access", "Config", "Config from GitHub", "Cloud", "GitHub", "This host", "Linked hosts", "Release"}

// doctorReport is everything one run found.
type doctorReport struct {
	Instance string    `json:"instance,omitempty"`
	User     string    `json:"user"`
	Root     bool      `json:"root"`
	Findings []finding `json:"findings"`
	// NeedRoot names checks skipped because this account can't read what
	// they need; `sudo runner-warden doctor` runs them.
	NeedRoot []string      `json:"needs_root,omitempty"`
	Took     time.Duration `json:"-"`
}

func (r *doctorReport) count(l level) int {
	n := 0
	for _, f := range r.Findings {
		if f.Level == l {
			n++
		}
	}
	return n
}

// fixes are the distinct fixes the doctor can run, worst problem first.
func (r *doctorReport) fixes() []*doctorFix {
	var out []*doctorFix
	seen := map[string]bool{}
	for _, lv := range []level{lvFail, lvWarn} {
		for _, f := range r.Findings {
			if f.Level != lv || f.Fix == nil || f.Fix.argv == nil || seen[f.Fix.Command] {
				continue
			}
			seen[f.Fix.Command] = true
			out = append(out, f.Fix)
		}
	}
	return out
}

type doctorOpts struct {
	offline bool
}

func doctorCmd() *cobra.Command {
	var asJSON, fix, yes, offline, noSudo bool
	c := &cobra.Command{
		Use:     "doctor",
		Aliases: []string{"check"},
		Short:   "Check everything, say what is wrong and how to fix it",
		Long: "doctor checks the service and its control socket, your access to it, the config, config sync from GitHub, " +
			"the GitHub and ghcr.io sign-ins, this host's Docker, memory and disk, and every linked host. " +
			"It works when the service is down, and changes nothing unless you pick a fix.\n\n" +
			"Some checks need root (the config, tokens, SSH to linked hosts). On a terminal doctor offers to run them with sudo; " +
			"otherwise run `sudo runner-warden doctor`.\n\n" +
			"--fix goes through the fixes it found and asks before each. Without a terminal, --fix --yes runs only the fixes " +
			"that stop nothing. Exits 1 when something is broken.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			if fix && !ui.Interactive && !yes {
				return errors.New("--fix asks before each fix: run it on a terminal, or add --yes to run the fixes that stop nothing")
			}
			if !asJSON && !noSudo && os.Geteuid() != 0 && ui.Interactive {
				if why := rootOnly(); why != "" {
					fmt.Fprintf(out, "  %s As %s, doctor can't read %s.\n", ui.Mark("item"), currentUser(), why)
					ok, err := clikit.Confirm(ui, "Run every check with sudo? Nothing is changed without asking.", true)
					if err != nil {
						return err
					}
					if ok {
						return sudoSelf()
					}
					fmt.Fprintln(out)
				}
			}
			o := doctorOpts{offline: offline}
			if asJSON {
				rep := runDoctor(ctx, o)
				e := json.NewEncoder(out)
				e.SetIndent("", "  ")
				if err := e.Encode(rep); err != nil {
					return err
				}
				if rep.count(lvFail) > 0 {
					return exitCode(1)
				}
				return nil
			}
			rep := doctorWithSpinner(ctx, o)
			renderDoctor(out, rep)
			fixes := rep.fixes()
			if len(fixes) > 0 && !fix && ui.Interactive {
				ok, err := clikit.Confirm(ui, fmt.Sprintf("Go through %s now? Each one asks first.", fixCount(len(fixes))), false)
				if err != nil && !errors.Is(err, clikit.ErrCancelled) {
					return err
				}
				fix = ok
			}
			if fix && len(fixes) > 0 {
				if ran := applyFixes(ctx, out, fixes, yes); ran > 0 {
					fmt.Fprintln(out)
					rep = doctorWithSpinner(ctx, o)
					renderDoctor(out, rep)
				}
			}
			if rep.count(lvFail) > 0 {
				return exitCode(1)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print the findings as JSON")
	c.Flags().BoolVar(&fix, "fix", false, "go through the fixes found, asking before each")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "with --fix: run the fixes that stop nothing without asking")
	c.Flags().BoolVar(&offline, "offline", false, "skip checks that call GitHub, ghcr.io or the release feed")
	c.Flags().BoolVar(&noSudo, "no-sudo", false, "don't offer to re-run with sudo")
	return c
}

func doctorWithSpinner(ctx context.Context, o doctorOpts) *doctorReport {
	s := clikit.Spin(ui, "Checking the service, config, GitHub and hosts")
	rep := runDoctor(ctx, o)
	s.Stop(true, fmt.Sprintf("Checked %s in %s", plural(len(rep.Findings), "thing"), rep.Took.Round(100*time.Millisecond)))
	return rep
}

// renderDoctor prints the findings by section, then a summary line.
func renderDoctor(out io.Writer, rep *doctorReport) {
	for _, sec := range sections {
		var fs []finding
		for _, f := range rep.Findings {
			if f.Section == sec {
				fs = append(fs, f)
			}
		}
		if len(fs) == 0 {
			continue
		}
		width := 0
		for _, f := range fs {
			width = max(width, len([]rune(f.Name)))
		}
		fmt.Fprintf(out, "\n  %s\n", ui.Bold(sec))
		for _, f := range fs {
			name := f.Name + strings.Repeat(" ", width-len([]rune(f.Name)))
			detail := f.Detail
			if f.Level == lvInfo {
				detail = ui.Paint(clikit.Palette.Muted, detail)
			}
			fmt.Fprintf(out, "  %s %s  %s\n", levelMark(f.Level), ui.Bold(name), detail)
			for _, m := range f.More {
				fmt.Fprintf(out, "      %s\n", ui.Paint(clikit.Palette.Muted, m))
			}
			if f.Fix != nil && f.Level >= lvWarn {
				fmt.Fprintf(out, "      %s %s\n", ui.Paint(clikit.Palette.Muted, "fix:"), ui.Paint(clikit.Palette.Accent, f.Fix.Command))
			}
		}
	}
	fmt.Fprintln(out)
	if len(rep.NeedRoot) > 0 {
		fmt.Fprintf(out, "  %s Skipped as %s: %s. Run %s to check those too.\n", ui.Mark("item"), rep.User,
			strings.Join(rep.NeedRoot, ", "), ui.Paint(clikit.Palette.Accent, "sudo runner-warden doctor"))
	}
	fails, warns := rep.count(lvFail), rep.count(lvWarn)
	switch {
	case fails == 0 && warns == 0:
		fmt.Fprintf(out, "  %s Everything looks right.\n", ui.Mark("ok"))
	case fails == 0:
		fmt.Fprintf(out, "  %s Working, with %s.\n", ui.Mark("warn"), plural(warns, "warning"))
	default:
		s := plural(fails, "problem")
		if warns > 0 {
			s += " and " + plural(warns, "warning")
		}
		fmt.Fprintf(out, "  %s %s.\n", ui.Mark("fail"), upperFirst(s))
	}
	if n := len(rep.fixes()); n > 0 && !ui.Interactive {
		fmt.Fprintf(out, "  %s %s can be run for you: %s\n", ui.Mark("item"), fixCount(n), ui.Paint(clikit.Palette.Accent, "runner-warden doctor --fix"))
	}
	fmt.Fprintln(out)
}

func fixCount(n int) string {
	if n == 1 {
		return "1 fix"
	}
	return fmt.Sprintf("%d fixes", n)
}

func levelMark(l level) string {
	switch l {
	case lvInfo:
		return ui.Mark("item")
	case lvWarn:
		return ui.Mark("warn")
	case lvFail:
		return ui.Mark("fail")
	}
	return ui.Mark("ok")
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// applyFixes asks before each fix and runs the ones agreed to. Without a
// terminal (--yes) it runs only those that stop nothing. It returns how
// many ran.
func applyFixes(ctx context.Context, out io.Writer, fixes []*doctorFix, yes bool) int {
	ran := 0
	for _, f := range fixes {
		fmt.Fprintf(out, "\n  %s %s\n    %s %s\n", ui.Mark("pick"), ui.Bold(f.Text), ui.Paint(clikit.Palette.Muted, "runs"), ui.Paint(clikit.Palette.Accent, f.Command))
		do := false
		switch {
		case ui.Interactive:
			ok, err := clikit.Confirm(ui, "Run it?", !f.Stops)
			if errors.Is(err, clikit.ErrCancelled) {
				return ran
			}
			do = ok
		case yes && !f.Stops:
			do = true
		default:
			fmt.Fprintf(out, "  %s skipped: it stops something, so it needs a terminal to ask on\n", ui.Mark("item"))
		}
		if !do {
			continue
		}
		argv := slices.Clone(f.argv)
		if f.Root && os.Geteuid() != 0 {
			argv = append([]string{"sudo", "--"}, argv...)
		}
		c := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // a fixed fix command shown to the person before it runs
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, out, out
		if err := c.Run(); err != nil {
			fmt.Fprintf(out, "  %s %s: %v\n", ui.Mark("fail"), f.Text, err)
			continue
		}
		ran++
		fmt.Fprintf(out, "  %s done\n", ui.Mark("ok"))
	}
	return ran
}

// rootOnly names what this account can't read that doctor needs, or "".
func rootOnly() string {
	inst, err := resolveInstance()
	if err != nil {
		return ""
	}
	var cant []string
	if denied(config.Path(inst)) {
		cant = append(cant, "the config")
	}
	if denied(ghlink.Path(inst)) {
		cant = append(cant, "the GitHub sign-in")
	}
	if denied(filepath.Join(config.StateDir, inst)) {
		cant = append(cant, "the SSH keys for linked hosts")
	}
	return strings.Join(cant, ", ")
}

func denied(p string) bool {
	f, err := os.Open(p) //nolint:gosec // a fixed runner-warden path, opened to see if it can be
	if err != nil {
		return errors.Is(err, fs.ErrPermission)
	}
	_ = f.Close()
	return false
}

// sudoSelf runs this doctor again as root, with the same flags.
func sudoSelf() error {
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return errors.New("sudo is not installed: run doctor as root")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := append([]string{"sudo", "--", exe}, os.Args[1:]...)
	args = append(args, "--no-sudo")
	env := os.Environ()
	return syscall.Exec(sudo, args, env) //nolint:gosec // this binary and the person's own arguments
}

func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return fmt.Sprintf("uid %d", os.Geteuid())
}
