package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/configsync"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// configSourceCmd links the instance's config to a file in GitHub.
func configSourceCmd() *cobra.Command {
	var req configsync.LinkRequest
	var yes bool
	c := &cobra.Command{
		Use:   "source",
		Short: "Link the config to a file in GitHub, or manage it on this host",
		Long: `source picks where this instance's config.toml comes from.

In a terminal it asks: "Link GitHub" lists the repos your GitHub sign-in
(gh) can see and the .toml files in the one you pick; "I don't want to use
GitHub" keeps config.toml on this host. With --repo and --path it links
without asking.

Once linked, the service checks the file every interval (default 5m). A new
version is validated first, the old config is kept as config.toml.last-good,
and the service restarts in place to use it: running jobs keep going. If it
cannot start with the new version, the last good config goes back and the
commit is not tried again until the file changes.

The service reads GitHub with its own token (github.token_file, or
--token-file): it must be able to read the repo.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			cl, err := controlClient()
			if err != nil {
				return err
			}
			if !req.Off && req.Repo == "" && req.Path == "" {
				if !ui.Interactive {
					return errors.New("name the file with --repo and --path, or pass --off")
				}
				cur, err := cl.ConfigSync(ctx, configsync.SyncRequest{})
				if err == nil {
					fmt.Fprintf(out, "  Config: %s\n\n", cur.Summary())
				}
				items := []clikit.Item{
					{Label: "Link GitHub", Hint: "pick a runner-warden config file in one of your repos", Command: "runner-warden config source --repo OWNER/NAME --path FILE"},
					{Label: "I don't want to use GitHub", Hint: "keep config.toml on this host", Command: "runner-warden config source --off"},
				}
				i, err := clikit.Select(ui, "Where should this host's config come from?", items)
				if errors.Is(err, clikit.ErrCancelled) {
					return exitCode(130)
				}
				if err != nil {
					return err
				}
				if i == 1 {
					req.Off = true
				} else {
					if err := pickConfigFile(ctx, out, &req); err != nil {
						return err
					}
				}
			}
			return linkConfig(ctx, out, cl, req, yes)
		},
	}
	f := c.Flags()
	f.StringVar(&req.Repo, "repo", "", "owner/name of the repo holding the config")
	f.StringVar(&req.Path, "path", "", "path of the config file in the repo")
	f.StringVar(&req.Ref, "ref", "", "branch, tag or commit to follow (default: the repo's default branch)")
	f.StringVar(&req.Interval, "interval", "", "how often to check (default 5m, at least 1m)")
	f.StringVar(&req.TokenFile, "token-file", "", "token the service reads the repo with (default: github.token_file)")
	f.BoolVar(&req.Off, "off", false, "unlink: manage config.toml on this host again")
	f.BoolVarP(&yes, "yes", "y", false, "link without asking, even when the file differs from the live config")
	return c
}

// configSyncCmd checks the linked file now.
func configSyncCmd() *cobra.Command {
	var retry bool
	c := &cobra.Command{
		Use:   "sync",
		Short: "Check the linked config file in GitHub now and apply a new version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := controlClient()
			if err != nil {
				return err
			}
			st, err := cl.ConfigSync(cmd.Context(), configsync.SyncRequest{Retry: retry})
			if err != nil {
				return fmt.Errorf("daemon not reachable: %w", err)
			}
			return printSyncStatus(cmd.OutOrStdout(), st)
		},
	}
	c.Flags().BoolVar(&retry, "retry", false, "try a commit that was refused or rolled back again")
	return c
}

func printSyncStatus(out io.Writer, st configsync.Status) error {
	mark := "ok"
	switch st.Result {
	case configsync.ResultRejected, configsync.ResultRolledBack, configsync.ResultError:
		mark = "fail"
	case configsync.ResultRestarting:
		mark = "wait"
	case configsync.ResultOff:
		mark = "item"
	}
	fmt.Fprintf(out, "  %s %s\n", ui.Mark(mark), st.Summary())
	if st.LocalEdit {
		fmt.Fprintf(out, "  %s a hand edit of config.toml was replaced; change the file in GitHub instead\n", ui.Mark("warn"))
	}
	if mark == "fail" {
		if st.Result != configsync.ResultError {
			fmt.Fprintf(out, "  %s fix the file in GitHub, or run `runner-warden config sync --retry` once the cause has passed\n", ui.Mark("item"))
		}
		return exitCode(1)
	}
	return nil
}

// linkConfig previews the link, asks when it would change the live config,
// and links.
func linkConfig(ctx context.Context, out io.Writer, cl interface {
	ConfigSource(context.Context, configsync.LinkRequest) (configsync.LinkResponse, error)
}, req configsync.LinkRequest, yes bool) error {
	if req.Off {
		resp, err := cl.ConfigSource(ctx, req)
		if err != nil {
			return fmt.Errorf("daemon not reachable: %w", err)
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		fmt.Fprintf(out, "  %s config.toml is managed on this host; edit it and restart the service to apply\n", ui.Mark("ok"))
		return nil
	}
	preview := req
	preview.DryRun = true
	sp := clikit.Spin(ui, "reading "+req.Repo+"/"+req.Path+" with this host's token")
	resp, err := cl.ConfigSource(ctx, preview)
	if err != nil {
		sp.Stop(false, "")
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp.Error != "" {
		sp.Stop(false, "")
		return errors.New(resp.Error)
	}
	sp.Stop(true, fmt.Sprintf("%s@%s is a valid config (commit %s)", resp.Source.Path, resp.Source.Ref, configsync.Short(resp.Commit)))
	if resp.Diff == "" {
		fmt.Fprintf(out, "  %s it is the same as the live config\n", ui.Mark("ok"))
	} else {
		fmt.Fprintf(out, "\n  It differs from the live config:\n\n")
		for _, l := range strings.Split(strings.TrimRight(resp.Diff, "\n"), "\n") {
			switch {
			case strings.HasPrefix(l, "- "):
				l = ui.Paint(clikit.Palette.Danger, l)
			case strings.HasPrefix(l, "+ "):
				l = ui.Paint(clikit.Palette.OK, l)
			case strings.HasPrefix(l, "@@"):
				l = ui.Paint(clikit.Palette.Muted, l)
			}
			fmt.Fprintf(out, "    %s\n", l)
		}
		fmt.Fprintln(out)
		if !yes {
			ok, err := clikit.Confirm(ui, "Link it and apply this change now? Running jobs keep going.", true)
			if errors.Is(err, clikit.ErrNotInteractive) {
				return errors.New("the file differs from the live config: pass --yes to apply it")
			}
			if err != nil || !ok {
				fmt.Fprintf(out, "  %s nothing changed\n", ui.Mark("item"))
				return nil
			}
		}
	}
	req.Ref = resp.Source.Ref // link the branch the preview resolved
	resp, err = cl.ConfigSource(ctx, req)
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	fmt.Fprintf(out, "  %s linked: checked every %s\n", ui.Mark("ok"), resp.Status.Interval)
	return printSyncStatus(out, resp.Status)
}

// pickConfigFile is "Link GitHub": the person's own GitHub sign-in (gh)
// lists their repos and the .toml files in the one they pick.
func pickConfigFile(ctx context.Context, out io.Writer, req *configsync.LinkRequest) error {
	token, err := userGitHubToken(ctx)
	if err != nil {
		return err
	}
	rest, err := gh.NewREST(token)
	if err != nil {
		return err
	}
	repo, err := pickRepo(ctx, rest)
	if err != nil {
		return err
	}
	sp := clikit.Spin(ui, "finding .toml files in "+repo.Owner+"/"+repo.Name)
	files, err := rest.FindFiles(ctx, repo.Owner, repo.Name, repo.DefaultBranch, ".toml")
	sp.Stop(err == nil && len(files) > 0, fmt.Sprintf("%d found", len(files)))
	if len(files) == 0 {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s/%s has no .toml file on %s: add the config there first", repo.Owner, repo.Name, repo.DefaultBranch)
	}
	items := make([]clikit.Item, len(files))
	for i, f := range files {
		items[i] = clikit.Item{Label: f}
	}
	i, err := clikit.Select(ui, "Pick your runner-warden config file", items)
	if errors.Is(err, clikit.ErrCancelled) {
		return exitCode(130)
	}
	if err != nil {
		return err
	}
	req.Repo, req.Path, req.Ref = repo.Owner+"/"+repo.Name, files[i], repo.DefaultBranch
	return nil
}

func pickRepo(ctx context.Context, rest *gh.REST) (gh.Repo, error) {
	sp := clikit.Spin(ui, "listing your repos")
	all, err := rest.ListMyRepos(ctx)
	sp.Stop(err == nil, fmt.Sprintf("%d repos", len(all)))
	if err != nil {
		return gh.Repo{}, err
	}
	var repos []gh.Repo
	var items []clikit.Item
	for _, r := range all {
		if r.Archived {
			continue
		}
		hint := "public"
		if r.Private {
			hint = "private"
		}
		repos = append(repos, r)
		items = append(items, clikit.Item{Label: r.Owner + "/" + r.Name, Hint: hint})
	}
	if len(repos) == 0 {
		return gh.Repo{}, errors.New("your GitHub sign-in sees no repos")
	}
	i, err := clikit.Select(ui, "Which repo holds the config? (/ to search)", items)
	if errors.Is(err, clikit.ErrCancelled) {
		return gh.Repo{}, exitCode(130)
	}
	if err != nil {
		return gh.Repo{}, err
	}
	return repos[i], nil
}

// userGitHubToken is the person's own GitHub sign-in, from gh. It is used
// here only to browse; the service reads the file with its own token.
func userGitHubToken(ctx context.Context) (string, error) {
	c := exec.CommandContext(ctx, "gh", "auth", "token")
	if u := os.Getenv("SUDO_USER"); u != "" && os.Geteuid() == 0 {
		c = exec.CommandContext(ctx, "sudo", "-u", u, "-H", "gh", "auth", "token") //nolint:gosec // fixed args; SUDO_USER is only honoured when already root
	}
	b, err := c.Output()
	if t := strings.TrimSpace(string(b)); err == nil && t != "" {
		return t, nil
	}
	return "", errors.New("link GitHub first: run `gh auth login`, then try again (or name the file with --repo and --path)")
}
