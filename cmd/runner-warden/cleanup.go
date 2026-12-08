package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

func cleanupCmd() *cobra.Command {
	var dry, yes, asJSON bool
	var wait time.Duration
	var include, del []string
	c := &cobra.Command{
		Use:   "cleanup [host]",
		Short: "Free disk on every host: Linux, linked Linux hosts, Macs and Windows",
		Long: "Lists what can go on each host, lets you pick, then removes it, host by host.\n\n" +
			"Items marked auto are rebuildable and the automatic passes remove them too: unused Docker images " +
			"and old build cache, a Mac guest's Xcode, simulator, Homebrew, SwiftPM and CocoaPods caches, and " +
			"tools over its tool cache target. Items marked review (Docker volumes) start unticked. Tart VMs and " +
			"images start unticked and go only after you type each name: runner-warden can't tell whether one is " +
			"still a template, and never removes them on its own.\n\n" +
			"Without a terminal, pass --yes to remove the auto items, --include for review items (by id, e.g. " +
			"home-ci/volumes) and --delete with the name of each VM or image to remove.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := controlClient()
			if err != nil {
				return err
			}
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			out := ui.Out
			if asJSON {
				ui.TTY, ui.Interactive = false, false
			}
			var s *clikit.Spinner
			if !asJSON {
				s = clikit.Spin(ui, "looking at what can go on each host")
			}
			plan, err := cl.Cleanup(cmd.Context(), hookapi.CleanupRequest{Host: host, DryRun: true})
			if err == nil && plan.Error != "" {
				err = errors.New(plan.Error)
			}
			if err != nil {
				if s != nil {
					s.Stop(false, "could not list what can go")
				}
				return err
			}
			if asJSON {
				e := json.NewEncoder(cmd.OutOrStdout())
				e.SetIndent("", "  ")
				return e.Encode(plan)
			}
			s.Stop(true, fmt.Sprintf("looked at %s", plural(len(plan.Hosts), "host")))

			rows, refs := cleanupRows(plan.Hosts, include, del)
			if dry {
				printCleanupPlan(rows, plan.Hosts)
				return nil
			}
			switch {
			case ui.Interactive && !yes:
				fmt.Fprintln(out)
				rows, err = clikit.Checklist(ui, "What should go?", rows, selectedSummary(refs))
				if errors.Is(err, clikit.ErrCancelled) {
					return exitCode(130)
				}
				if err != nil {
					return err
				}
			case !yes:
				printCleanupPlan(rows, plan.Hosts)
				return errors.New("no terminal to ask on: pass --yes to remove the auto items (add --include and --delete for the others)")
			}

			// Typed names for VMs and images, one at a time.
			names := slices.Clone(del)
			picked := map[string][]string{}
			for i, r := range rows {
				ref := refs[i]
				if r.Header || !r.Checked || ref.item == nil {
					continue
				}
				it := ref.item
				if it.Class == core.CleanConfirm && !slices.Contains(names, it.Name) {
					if !ui.Interactive {
						continue
					}
					ok, err := clikit.ConfirmTyped(ui, kindOf(it), it.Name, "runner-warden can't tell whether another VM is cloned from it.")
					if err != nil {
						return err
					}
					if !ok {
						fmt.Fprintf(out, "  %s kept %s\n", ui.Mark("item"), it.Name)
						continue
					}
					names = append(names, it.Name)
				}
				picked[ref.host] = append(picked[ref.host], it.ID)
			}
			if len(picked) == 0 {
				fmt.Fprintf(out, "  %s nothing picked, nothing removed\n", ui.Mark("ok"))
				return nil
			}

			fmt.Fprintln(out)
			var total int64
			failed := false
			for _, h := range plan.Hosts {
				ids := picked[h.Host]
				if len(ids) == 0 {
					continue
				}
				items := make([]string, len(ids))
				for i, id := range ids {
					items[i] = h.Host + "/" + id
				}
				msg := "cleaning " + h.Host
				if h.Kind == "mac" && wait > 0 {
					msg += fmt.Sprintf(" (waiting up to %s for a running job)", wait)
				}
				sp := clikit.Spin(ui, msg)
				res, err := cl.Cleanup(cmd.Context(), hookapi.CleanupRequest{Host: h.Host, Items: items, Delete: names, WaitSeconds: int(wait / time.Second)})
				if err == nil && res.Error != "" {
					err = errors.New(res.Error)
				}
				if err != nil {
					sp.Stop(false, h.Host+": "+err.Error())
					failed = true
					continue
				}
				for _, r := range res.Hosts {
					if r.Error != "" {
						sp.Stop(false, r.Host+": "+r.Error)
						failed = true
						continue
					}
					total += r.Freed
					note := r.Host + " " + freedText(r)
					sp.Stop(true, note)
					for _, k := range r.Kept {
						fmt.Fprintf(out, "    %s kept %s\n", ui.Mark("warn"), k)
					}
				}
			}
			fmt.Fprintln(out)
			if total > 0 {
				fmt.Fprintf(out, "  %s freed %s in all\n", ui.Mark("ok"), ui.Bold(clikit.Size(total)))
			}
			if failed {
				return errors.New("cleanup did not finish on every host")
			}
			return nil
		},
	}
	c.Flags().BoolVar(&dry, "dry-run", false, "only list what can go")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "remove the auto items without asking (and --include/--delete ones)")
	c.Flags().BoolVar(&asJSON, "json", false, "print the plan as JSON and remove nothing")
	c.Flags().DurationVar(&wait, "wait", 0, "how long to wait for a running job on a Mac (e.g. 30m)")
	c.Flags().StringSliceVar(&include, "include", nil, "review items to remove too, as host/id (e.g. home-ci/volumes)")
	c.Flags().StringSliceVar(&del, "delete", nil, "Tart VMs or images to delete, by name (repeatable)")
	return c
}

// rowRef ties a checklist row to its host and item.
type rowRef struct {
	host string
	item *core.CleanupItem
}

// cleanupRows turns a plan into checklist rows: auto items ticked, review
// items ticked when included, VMs and images ticked when named in del.
func cleanupRows(hosts []core.CleanupHost, include, del []string) ([]clikit.Check, []rowRef) {
	var rows []clikit.Check
	var refs []rowRef
	for hi := range hosts {
		h := &hosts[hi]
		head := ui.Bold(h.Host) + " " + ui.Paint(clikit.Palette.Muted, hostLine(*h))
		rows = append(rows, clikit.Check{Label: head, Header: true})
		refs = append(refs, rowRef{host: h.Host})
		if h.Error != "" {
			rows = append(rows, clikit.Check{Label: ui.Paint(clikit.Palette.Danger, h.Error), Header: true})
			refs = append(refs, rowRef{host: h.Host})
			continue
		}
		for ii := range h.Items {
			it := &h.Items[ii]
			c := clikit.Check{Label: it.Label, Detail: sizeText(it.Bytes)}
			switch it.Class {
			case core.CleanAuto:
				c.Tag, c.TagColor, c.Checked = "auto", clikit.Palette.Muted, true
			case core.CleanReview:
				c.Tag, c.TagColor = "review", clikit.Palette.Warn
				c.Checked = slices.Contains(include, h.Host+"/"+it.ID) || slices.Contains(include, it.ID)
			case core.CleanConfirm:
				c.Tag, c.TagColor = "asks you", clikit.Palette.Danger
				c.Checked = slices.Contains(del, it.Name)
			}
			rows = append(rows, c)
			refs = append(refs, rowRef{host: h.Host, item: it})
		}
	}
	return rows, refs
}

func selectedSummary(refs []rowRef) func([]clikit.Check) string {
	return func(rows []clikit.Check) string {
		var n int
		var b int64
		unknown, vms := false, 0
		for i, r := range rows {
			if r.Header || !r.Checked || refs[i].item == nil {
				continue
			}
			n++
			if refs[i].item.Bytes < 0 {
				unknown = true
			} else {
				b += refs[i].item.Bytes
			}
			if refs[i].item.Class == core.CleanConfirm {
				vms++
			}
		}
		s := fmt.Sprintf("Selected %s, %s", plural(n, "item"), ui.Bold(clikit.Size(b)))
		if unknown {
			s += " and caches sized once cleared"
		}
		if vms > 0 {
			s += "  " + ui.Paint(clikit.Palette.Danger, fmt.Sprintf("you will type the name of each of the %s", plural(vms, "VM or image")))
		}
		return s
	}
}

func printCleanupPlan(rows []clikit.Check, hosts []core.CleanupHost) {
	out := ui.Out
	for _, r := range rows {
		if r.Header {
			fmt.Fprintf(out, "\n  %s\n", r.Label)
			continue
		}
		box := "[ ]"
		if r.Checked {
			box = "[x]"
		}
		fmt.Fprintf(out, "    %s %-58s %10s  %s\n", box, r.Label, r.Detail, ui.Paint(r.TagColor, r.Tag))
	}
	for _, h := range hosts {
		if h.Kind == "mac" && slices.ContainsFunc(h.Items, func(i core.CleanupItem) bool { return i.Class == core.CleanConfirm }) {
			fmt.Fprintf(out, "\n  %s VMs and images go only with --delete <name>, or by typing the name in a terminal\n", ui.Mark("item"))
			break
		}
	}
}

func hostLine(h core.CleanupHost) string {
	kinds := map[string]string{"linux": "Linux, Docker", "linux-host": "linked Linux host", "mac": "macOS, Tart", "windows": "Windows"}
	s := kinds[h.Kind]
	if h.Free >= 0 && h.Size > 0 {
		s += fmt.Sprintf(", %s free of %s", clikit.Size(h.Free), clikit.Size(h.Size))
	}
	if h.Note != "" {
		s += ", " + h.Note
	}
	return s
}

func sizeText(b int64) string {
	if b < 0 {
		return "?"
	}
	return clikit.Size(b)
}

func kindOf(it *core.CleanupItem) string {
	if strings.HasPrefix(it.Label, "image ") {
		return "image"
	}
	return "Tart VM"
}

func freedText(h core.CleanupHost) string {
	s := "done"
	if h.Freed > 0 {
		s = "freed " + clikit.Size(h.Freed)
	}
	if h.Free >= 0 && h.Size > 0 {
		s += fmt.Sprintf(", %s free", clikit.Size(h.Free))
	}
	if h.Note != "" {
		s += ", " + h.Note
	}
	return s
}
