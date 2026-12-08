package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/depmap"
	gh "github.com/orimovo/runner-warden/internal/github"
)

func depsCmd() *cobra.Command {
	var asJSON, all bool
	var only []string
	c := &cobra.Command{
		Use:   "deps",
		Short: "Map images, volumes, folders, caches and tools across repos and runners",
		Long: "Reads every workflow (and .github/runner-warden.yml) on the default branch of each repo this " +
			"instance serves, and lists what the jobs bring onto the runners: Docker images (container:, " +
			"services:, docker:// steps, docker run/pull), named volumes and host folders they mount, paths " +
			"kept with actions/cache, tool versions from setup-* actions and apt packages installed in steps.\n\n" +
			"Each is shown with the repos and runners that use it. Anything two or more repos use is overlap; " +
			"where that overlap is on this instance's Linux runners, deps proposes the config that serves it " +
			"once ([auto_cache], [[cache]], [[linux.build]], [volume_gc] keep). It changes nothing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			token, err := gh.Token(cfg.GitHub.TokenFile)
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("%w (the token is readable by root: run `sudo runner-warden deps`)", err)
			}
			if err != nil {
				return err
			}
			rest, err := gh.NewREST(token)
			if err != nil {
				return err
			}
			if asJSON {
				ui.TTY, ui.Interactive = false, false
			}
			var bar *clikit.Bar
			in := depmap.ScanInput{Targets: cfgTargets(cfg), Prefix: cfg.Prefix, GH: rest, Only: only}
			var s *clikit.Spinner
			if !asJSON {
				s = clikit.Spin(ui, "listing repos")
				in.Progress = func(done, total int) {
					if s != nil {
						s.Stop(true, fmt.Sprintf("%d repos", total))
						s = nil
						bar = clikit.NewBar(ui, "reading workflows", int64(total), false)
					}
					bar.Set(int64(done))
				}
			}
			res, err := depmap.Scan(cmd.Context(), in)
			if s != nil {
				s.Stop(err == nil, "")
			}
			if err != nil {
				if bar != nil {
					bar.Fail("")
				}
				return err
			}
			if bar != nil {
				bar.Done(fmt.Sprintf("%d jobs' worth of uses", len(res.Uses)))
			}
			entries := depmap.Map(res.Uses)
			sugg := depmap.Suggest(entries, depConfig(cfg))
			if asJSON {
				return printJSON(cmd, struct {
					Repos       []string            `json:"repos"`
					Entries     []depmap.Entry      `json:"entries"`
					Suggestions []depmap.Suggestion `json:"suggestions"`
					Errors      []depmap.RepoError  `json:"errors,omitempty"`
					Uses        []depmap.Use        `json:"uses"`
				}{res.Repos, entries, sugg, res.Errors, res.Uses})
			}
			printDeps(ui.Out, ui, res, entries, sugg, all)
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print the map, every use and the suggestions as JSON")
	c.Flags().BoolVar(&all, "all", false, "also list what only one repo uses")
	c.Flags().StringSliceVar(&only, "repo", nil, "only these repos (owner/name; repeatable)")
	return c
}

func depConfig(cfg *config.Config) depmap.Config {
	dc := depmap.Config{
		AutoCacheScope: cfg.AutoCache.Scope,
		AllowedBinds:   cfg.Linux.AllowedBinds,
		VolumeGC:       cfg.VolumeGC.Enabled,
		VolumeKeep:     cfg.VolumeGC.Keep,
		Builds:         map[string][]string{},
	}
	if b, err := cfg.Limits.DefaultJobMem.MarshalText(); err == nil && cfg.Limits.DefaultJobMem > 0 {
		dc.DefaultJobMem = string(b)
	}
	for _, c := range cfg.Caches {
		dc.Caches = append(dc.Caches, depmap.CacheDir{Name: c.Name, HostPath: c.HostPath, ContainerPath: c.ContainerPath})
	}
	for _, b := range cfg.Linux.Builds {
		dc.Builds[b.Name] = b.Packages
	}
	return dc
}

var depTitles = map[depmap.Kind]string{
	depmap.Image: "Images", depmap.Volume: "Volumes", depmap.Folder: "Host folders",
	depmap.Cache: "Cached paths (actions/cache)", depmap.Tool: "Tools (setup-*)", depmap.Package: "apt packages",
}

func printDeps(out io.Writer, p clikit.Profile, res *depmap.Result, es []depmap.Entry, sugg []depmap.Suggestion, all bool) {
	shared, single := 0, 0
	for _, e := range es {
		if e.Overlap {
			shared++
		} else {
			single++
		}
	}
	fmt.Fprintf(out, "\n%s %s\n", p.Bold(fmt.Sprintf("%d repos", len(res.Repos))),
		p.Paint(clikit.Palette.Muted, fmt.Sprintf("· %d dependencies · %d shared by two or more repos", len(es), shared)))

	nameW := 0
	for _, e := range es {
		if (e.Overlap || all) && len(e.Name) > nameW {
			nameW = len(e.Name)
		}
	}
	nameW = min(nameW, 44)
	for _, k := range depmap.Kinds {
		var rows []depmap.Entry
		for _, e := range es {
			if e.Kind == k && (e.Overlap || all) {
				rows = append(rows, e)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(out, "\n%s\n", p.Paint(clikit.Palette.Accent, strings.ToUpper(depTitles[k])))
		for _, e := range rows {
			mark := " "
			if e.Overlap {
				mark = p.Mark("item")
				if len(e.OwnLinuxRepos) > 1 {
					mark = p.Paint(clikit.Palette.Warn, "●")
					if !p.Unicode {
						mark = p.Paint(clikit.Palette.Warn, "*")
					}
				}
			}
			n := e.Name
			if len(n) > nameW {
				n = n[:nameW-1] + "…"
			}
			repos := fmt.Sprintf("%d repo", len(e.Repos))
			if len(e.Repos) != 1 {
				repos += "s"
			}
			fmt.Fprintf(out, "  %s %-*s  %-8s %s\n", mark, nameW, n, repos,
				p.Paint(clikit.Palette.Muted, strings.Join(e.Runners, ", ")+"  "+shortList(e.Repos, 3)))
		}
	}
	if !all && single > 0 {
		fmt.Fprintf(out, "\n  %s\n", p.Paint(clikit.Palette.Muted, fmt.Sprintf("%d more used by one repo only: --all lists them", single)))
	}
	if shared > 0 {
		fmt.Fprintf(out, "\n  %s shared on this instance's Linux runners   %s shared elsewhere\n",
			p.Paint(clikit.Palette.Warn, "●"), p.Mark("item"))
	}

	if len(sugg) > 0 {
		fmt.Fprintf(out, "\n%s\n", p.Paint(clikit.Palette.Accent, "COULD MOVE INTO CONFIG"))
		for i, s := range sugg {
			fmt.Fprintf(out, "\n  %s %s\n", p.Bold(fmt.Sprintf("%d.", i+1)), p.Bold(s.Title))
			for _, l := range wrap(s.Why, max(40, min(p.Width, 100)-5)) {
				fmt.Fprintf(out, "     %s\n", p.Paint(clikit.Palette.Muted, l))
			}
			fmt.Fprintf(out, "     %s\n", p.Paint(clikit.Palette.Muted, "in "+s.File+":"))
			for _, l := range strings.Split(s.Snippet, "\n") {
				if l == "" {
					fmt.Fprintln(out)
					continue
				}
				fmt.Fprintf(out, "       %s\n", p.Paint(clikit.Palette.Accent, l))
			}
		}
	} else if shared > 0 {
		fmt.Fprintf(out, "\n  %s nothing shared on this instance's Linux runners that config could serve once\n", p.Mark("ok"))
	}
	for _, e := range res.Errors {
		fmt.Fprintf(out, "\n  %s %s: %s", p.Mark("warn"), e.Repo, e.Error)
	}
	fmt.Fprintln(out)
}

func shortList(s []string, n int) string {
	if len(s) <= n {
		return strings.Join(s, ", ")
	}
	return strings.Join(s[:n], ", ") + fmt.Sprintf(", +%d", len(s)-n)
}

// wrap breaks s into lines of at most width runes, at spaces.
func wrap(s string, width int) []string {
	var lines []string
	line := ""
	for _, w := range strings.Fields(s) {
		if line != "" && len([]rune(line))+1+len([]rune(w)) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += w
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}
