package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// `runner-warden cloud`: link this instance to runner-warden Cloud, the
// hosted dashboard. Optional; nothing leaves the host until it is linked.

func cloudCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "cloud",
		Short: "Link this host to runner-warden Cloud, the hosted dashboard",
		Long: "runner-warden Cloud shows every host's memory, disk, images, caches and jobs in one dashboard, " +
			"with safe fixes a click away. Linking is optional: until you link, nothing leaves this host.\n\n" +
			"The host connects out over HTTPS only (no port is opened) and carries out only the actions its " +
			"cloud.actions setting allows: \"read-only\", \"safe\" (default: everything but deleting what cannot be " +
			"rebuilt) or \"all\".",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !ui.Interactive {
				return cloudStatus(cmd.Context(), cmd.OutOrStdout(), false)
			}
			return cloudMenu(cmd)
		},
	}
	c.AddCommand(cloudLinkCmd(), cloudUnlinkCmd(), cloudStatusCmd())
	return c
}

// cloudMenu is `cloud` on a terminal: the link as it stands, then what can
// be done with it.
func cloudMenu(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	cl, err := controlClient()
	if err != nil {
		return err
	}
	cur, err := cl.CloudLink(cmd.Context(), hookapi.CloudLinkRequest{})
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp := cur.Error; resp != "" {
		return errors.New(resp)
	}
	fmt.Fprintf(out, "  Cloud: %s\n\n", cloudLine(cur.Link))
	choices := cloudChoices(cur.Link)
	i, err := clikit.Select(ui, "What do you want to do?", choices)
	if errors.Is(err, clikit.ErrCancelled) {
		return exitCode(130)
	}
	if err != nil {
		return err
	}
	var sub *cobra.Command
	switch choices[i].Label {
	case "Unlink":
		sub = cloudUnlinkCmd()
	case "Link", "Link again":
		sub = cloudLinkCmd()
	default: // keep it
		return nil
	}
	sub.SetContext(cmd.Context())
	sub.SetOut(out)
	sub.SetArgs(nil)
	return sub.RunE(sub, nil)
}

// cloudChoices are what the link offers: link when there is none; keep,
// link again (with a new code: the dashboard keeps the host's record) or
// unlink when there is one.
func cloudChoices(l cloudlink.Info) []clikit.Item {
	if !l.Linked {
		return []clikit.Item{{Label: "Link", Hint: "with the code from the dashboard's Add host", Command: "runner-warden cloud link"}}
	}
	again := clikit.Item{Label: "Link again", Hint: "with a new code from Add host; the dashboard keeps this host's history", Command: "runner-warden cloud link"}
	if l.Revoked != "" {
		return []clikit.Item{again, {Label: "Unlink", Hint: "forget the link on this host", Command: "runner-warden cloud unlink"}}
	}
	return []clikit.Item{
		{Label: "Keep it", Hint: "change nothing", Command: "runner-warden cloud status"},
		again,
		{Label: "Unlink", Hint: "stop reporting and forget the link", Command: "runner-warden cloud unlink"},
	}
}

func cloudLinkCmd() *cobra.Command {
	var server, name string
	c := &cobra.Command{
		Use:   "link [CODE]",
		Short: "Link with the 8-character code from the dashboard's Add host",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			code := ""
			if len(args) == 1 {
				code = args[0]
			}
			if code == "" {
				if !ui.Interactive {
					return errors.New("pass the code from the dashboard: runner-warden cloud link CODE")
				}
				fmt.Fprintf(out, "In runner-warden Cloud, open %s and pick %s to get a code.\n\n",
					ui.Bold(cloudlink.Server(server)), ui.Bold("Add host"))
				code = prompt(out, bufio.NewReader(os.Stdin), "Code")
				if code == "" {
					return exitCode(130)
				}
			}
			cl, err := controlClient()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			sp := clikit.Spin(ui, "linking with runner-warden Cloud")
			resp, err := cl.CloudLink(ctx, hookapi.CloudLinkRequest{Code: code, Server: server, Name: name})
			if err == nil && resp.Error != "" {
				err = errors.New(resp.Error)
			}
			sp.Stop(err == nil, "")
			if err != nil {
				return err
			}
			l := resp.Link
			ws := l.WorkspaceName
			if ws == "" {
				ws = l.Workspace
			}
			fmt.Fprintf(out, "  %s linked to %s as %s\n", ui.Mark("ok"), ui.Bold(ws), ui.Bold(l.HostName))
			fmt.Fprintf(out, "  Cloud may ask this host for %s actions (cloud.actions in config.toml).\n", ui.Bold(l.Actions))
			return nil
		},
	}
	c.Flags().StringVar(&server, "server", "", "Cloud address (default "+cloudlink.DefaultServer+", or RUNNER_WARDEN_CLOUD_URL)")
	c.Flags().StringVar(&name, "name", "", "name in the dashboard (default: the instance name)")
	return c
}

func cloudUnlinkCmd() *cobra.Command {
	var yes bool
	c := &cobra.Command{
		Use:   "unlink",
		Short: "Stop reporting to runner-warden Cloud and forget the link",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cl, err := controlClient()
			if err != nil {
				return err
			}
			cur, err := cl.CloudLink(cmd.Context(), hookapi.CloudLinkRequest{})
			if err != nil {
				return fmt.Errorf("daemon not reachable: %w", err)
			}
			if !cur.Link.Linked {
				fmt.Fprintln(out, "Not linked to runner-warden Cloud.")
				return nil
			}
			if !yes {
				ok, err := clikit.Confirm(ui, "Unlink this host from runner-warden Cloud?", false)
				if errors.Is(err, clikit.ErrNotInteractive) {
					return errors.New("pass --yes to unlink without a terminal")
				}
				if err != nil || !ok {
					return exitCode(130)
				}
			}
			resp, err := cl.CloudLink(cmd.Context(), hookapi.CloudLinkRequest{Off: true})
			if err == nil && resp.Error != "" {
				err = errors.New(resp.Error)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "  %s unlinked: nothing is sent to Cloud now\n", ui.Mark("ok"))
			return nil
		},
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

func cloudStatusCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "status",
		Short: "Show the link and how its connection is doing",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cloudStatus(cmd.Context(), cmd.OutOrStdout(), asJSON)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}

func cloudStatus(ctx context.Context, out io.Writer, asJSON bool) error {
	cl, err := controlClient()
	if err != nil {
		return err
	}
	resp, err := cl.CloudLink(ctx, hookapi.CloudLinkRequest{})
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp.Link)
	}
	fmt.Fprintln(out, cloudLine(resp.Link))
	return nil
}

// cloudLine is the link in one line, for `cloud` and `status`.
func cloudLine(l cloudlink.Info) string {
	ws := l.WorkspaceName
	if ws == "" {
		ws = l.Workspace
	}
	switch {
	case !l.Linked && l.LastError != "":
		return "not linked: " + l.LastError
	case !l.Linked:
		return "not linked (runner-warden cloud link)"
	case l.Revoked != "":
		return fmt.Sprintf("%s: Cloud removed this host; link again with runner-warden cloud link", ws)
	case l.Connected:
		s := fmt.Sprintf("connected to %s as %s, last report %s ago, actions %s", ws, l.HostName, time.Since(l.LastReport).Round(time.Second), l.Actions)
		if l.Watching {
			s += " (someone is watching)"
		}
		return s
	case l.LastError != "":
		return fmt.Sprintf("linked to %s, not connected: %s", ws, l.LastError)
	default:
		return fmt.Sprintf("linked to %s, connecting", ws)
	}
}
