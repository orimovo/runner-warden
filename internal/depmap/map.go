package depmap

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

// Entry is one dependency and everyone who uses it.
type Entry struct {
	Kind    Kind     `json:"kind"`
	Name    string   `json:"name"`
	Repos   []string `json:"repos"`
	Runners []string `json:"runners"`
	Jobs    int      `json:"jobs"`
	// Overlap is true when two or more repos use it.
	Overlap bool `json:"overlap"`
	// OwnLinuxRepos are the repos using it on this instance's Linux runners,
	// where config can serve it once.
	OwnLinuxRepos []string `json:"own_linux_repos,omitempty"`
}

// Map groups uses by kind and name: overlapping first within each kind,
// then by how many repos use it.
func Map(uses []Use) []Entry {
	type key struct {
		k Kind
		n string
	}
	idx := map[key]*Entry{}
	var order []key
	for _, u := range uses {
		k := key{u.Kind, normalize(u.Kind, u.Name)}
		e, ok := idx[k]
		if !ok {
			e = &Entry{Kind: k.k, Name: k.n}
			idx[k] = e
			order = append(order, k)
		}
		e.Jobs++
		e.Repos = addSorted(e.Repos, u.Repo)
		e.Runners = addSorted(e.Runners, u.Runner)
		if u.Runner == RunnerLinux {
			e.OwnLinuxRepos = addSorted(e.OwnLinuxRepos, u.Repo)
		}
	}
	out := make([]Entry, 0, len(order))
	for _, k := range order {
		e := idx[k]
		e.Overlap = len(e.Repos) > 1
		out = append(out, *e)
	}
	rank := map[Kind]int{}
	for i, k := range Kinds {
		rank[k] = i
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Kind != b.Kind {
			return rank[a.Kind] < rank[b.Kind]
		}
		if len(a.Repos) != len(b.Repos) {
			return len(a.Repos) > len(b.Repos)
		}
		return a.Name < b.Name
	})
	return out
}

func addSorted(s []string, v string) []string {
	i, found := slices.BinarySearch(s, v)
	if found {
		return s
	}
	return slices.Insert(s, i, v)
}

// normalize makes the same thing spelled two ways one entry: Docker Hub's
// implied registry and library/, and a home folder written as ~ or $HOME.
func normalize(k Kind, n string) string {
	switch k {
	case Image:
		n = strings.TrimPrefix(n, "docker.io/")
		n = strings.TrimPrefix(n, "index.docker.io/")
		n = strings.TrimPrefix(n, "library/")
		if !strings.Contains(lastSegment(n), ":") && !strings.Contains(n, "@") {
			n += ":latest"
		}
	case Cache, Folder:
		for _, h := range []string{"$HOME/", "${HOME}/", "/home/runner/"} {
			if rest, ok := strings.CutPrefix(n, h); ok {
				n = "~/" + rest
			}
		}
		n = strings.TrimSuffix(n, "/")
	}
	return n
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// Config is what Suggest needs to know of the instance's config.
type Config struct {
	AutoCacheScope string     // repo | org | off
	Caches         []CacheDir // [[cache]]
	AllowedBinds   []string   // linux.allowed_binds
	VolumeGC       bool       // volume_gc.enabled
	VolumeKeep     []string   // volume_gc.keep (path.Match globs)
	Builds         map[string][]string
	DefaultJobMem  string // limits.default_job_mem: a [[cost]] needs a mem
}

// CacheDir is one [[cache]].
type CacheDir struct{ Name, HostPath, ContainerPath string }

// Suggestion is config that would serve overlapping dependencies once.
type Suggestion struct {
	Title   string   `json:"title"`
	Why     string   `json:"why"`
	File    string   `json:"file"` // config.toml, or a workflow
	Snippet string   `json:"snippet"`
	Covers  []string `json:"covers"` // the entries it serves, "kind name"
}

// autoCached maps the paths workflows cache by hand to the automatic cache
// that keeps them already (see autocache).
var autoCached = map[string]string{
	"~/.npm":                      "npm",
	"~/.cache/pip":                "pip",
	"~/go/pkg/mod":                "go modules",
	"~/.cache/go-build":           "go build",
	"~/.gradle/caches":            "gradle",
	"~/.gradle/wrapper":           "gradle",
	"~/.gradle":                   "gradle",
	"~/.nuget/packages":           "nuget",
	"~/.pub-cache":                "pub",
	"~/.cache/yarn":               "yarn",
	"~/.terraform.d/plugin-cache": "terraform",
}

// Suggest proposes config for overlap on this instance's Linux runners,
// where runner-warden can keep one copy for every repo. Overlap only on
// GitHub-hosted or other runners gets no suggestion.
func Suggest(es []Entry, c Config) []Suggestion {
	var out []Suggestion
	shared := func(e Entry) bool { return len(e.OwnLinuxRepos) > 1 }

	// Tools and hand-cached package folders: the automatic cache.
	var auto, autoSkip []string
	var autoRepos []string
	for _, e := range es {
		if !shared(e) {
			continue
		}
		_, known := autoCached[e.Name]
		if e.Kind == Tool || (e.Kind == Cache && known) {
			if e.Kind == Cache {
				autoSkip = append(autoSkip, string(e.Kind)+" "+e.Name)
			}
			auto = append(auto, string(e.Kind)+" "+e.Name)
			for _, r := range e.OwnLinuxRepos {
				autoRepos = addSorted(autoRepos, r)
			}
		}
	}
	switch {
	case len(auto) > 0 && c.AutoCacheScope != "org":
		why := "Each repo downloads these into its own cache today"
		if c.AutoCacheScope == "off" {
			why = "Automatic caches are off, so every job downloads these again"
		}
		out = append(out, Suggestion{
			Title: "Share tool and package caches across repos",
			Why: why + ". With scope org the repos of an owner share one warm cache " +
				"(they must trust each other: a job can write what the next one reads).",
			File:    "config.toml",
			Snippet: "[auto_cache]\nscope = \"org\"",
			Covers:  auto,
		})
	case len(autoSkip) > 0:
		out = append(out, Suggestion{
			Title: "Skip actions/cache where the runner keeps the cache",
			Why: "runner-warden keeps these folders on the machine already; actions/cache still downloads " +
				"its copy on every hit. In " + strings.Join(autoRepos, ", ") + ".",
			File: "workflow",
			Snippet: "- id: rw\n  run: echo \"dir=${RW_CACHE_DIR:-}\" >> \"$GITHUB_OUTPUT\"\n" +
				"- if: steps.rw.outputs.dir == ''\n  uses: actions/cache@v5",
			Covers: autoSkip,
		})
	}

	// Other hand-cached folders and bind-mounted host folders: [[cache]].
	for _, e := range es {
		if !shared(e) || (e.Kind != Cache && e.Kind != Folder) {
			continue
		}
		if _, known := autoCached[e.Name]; known && e.Kind == Cache {
			continue
		}
		if hasCache(c.Caches, e.Name) || (e.Kind == Folder && allowed(c.AllowedBinds, e.Name)) {
			continue
		}
		if e.Kind == Folder && !strings.HasPrefix(e.Name, "/") {
			continue // a folder in the runner's home or workspace: per job
		}
		p := strings.Replace(e.Name, "~/", "/home/runner/", 1)
		if !strings.HasPrefix(p, "/") {
			continue // relative to the workspace: per job
		}
		name := cacheName(p)
		host := "/var/cache/runner-warden/shared/" + name
		snip := fmt.Sprintf("[[cache]]\nname = %q\nhost_path = %q\ncontainer_path = %q", name, host, p)
		why := "actions/cache uploads and downloads it in " + strings.Join(e.OwnLinuxRepos, ", ") +
			"; a [[cache]] keeps one copy on the machine for all of them."
		if e.Kind == Folder {
			snip = fmt.Sprintf("[[cache]]\nname = %q\nhost_path = %q", name, p)
			why = "Bind-mounted by " + strings.Join(e.OwnLinuxRepos, ", ") +
				"; a [[cache]] creates it with the runner's owner and mounts it in every runner and job container."
		}
		out = append(out, Suggestion{
			Title: "Keep " + e.Name + " as a shared cache", Why: why,
			File: "config.toml", Snippet: snip, Covers: []string{string(e.Kind) + " " + e.Name},
		})
	}

	// apt packages installed by hand in several repos: one built image.
	var pkgs, covers, repos []string
	for _, e := range es {
		if e.Kind != Package || !shared(e) || inBuilds(c.Builds, e.Name) {
			continue
		}
		pkgs = append(pkgs, e.Name)
		covers = append(covers, string(e.Kind)+" "+e.Name)
		for _, r := range e.OwnLinuxRepos {
			repos = addSorted(repos, r)
		}
	}
	if len(pkgs) > 0 {
		sort.Strings(pkgs)
		var b strings.Builder
		fmt.Fprintf(&b, "[[linux.build]]\nname = \"common\"\npackages = [%s]\n", quoteList(pkgs))
		mem := c.DefaultJobMem
		if mem == "" {
			mem = "4GiB"
		}
		for _, r := range repos {
			fmt.Fprintf(&b, "\n[[cost]]\nmatch = %q\nimage = \"common\"\nmem = %q\n", r+"/*/*", mem)
		}
		out = append(out, Suggestion{
			Title: "Build the packages several repos install into one runner image",
			Why: "These are apt-installed in a step by more than one repo, on every job. A [[linux.build]] " +
				"image has them already; the [[cost]] rules give it to those repos' jobs.",
			File: "config.toml", Snippet: strings.TrimRight(b.String(), "\n"), Covers: covers,
		})
	}

	// Named volumes several repos share: keep them from volume GC.
	if c.VolumeGC {
		var keep, vc []string
		for _, e := range es {
			if e.Kind == Volume && shared(e) && !matchAny(c.VolumeKeep, e.Name) {
				keep = append(keep, e.Name)
				vc = append(vc, string(e.Kind)+" "+e.Name)
			}
		}
		if len(keep) > 0 {
			all := append(slices.Clone(c.VolumeKeep), keep...)
			out = append(out, Suggestion{
				Title: "Keep the volumes several repos share",
				Why:   "Volume GC removes a volume no container uses once it is old enough; these are shared state.",
				File:  "config.toml", Snippet: "[volume_gc]\nkeep = [" + quoteList(all) + "]", Covers: vc,
			})
		}
	}
	return out
}

func hasCache(cs []CacheDir, p string) bool {
	full := strings.Replace(p, "~/", "/home/runner/", 1)
	for _, c := range cs {
		if c.ContainerPath == full || c.HostPath == full {
			return true
		}
	}
	return false
}

func allowed(binds []string, p string) bool {
	for _, b := range binds {
		if p == b || strings.HasPrefix(p, strings.TrimSuffix(b, "/")+"/") {
			return true
		}
	}
	return false
}

func inBuilds(bs map[string][]string, pkg string) bool {
	for _, ps := range bs {
		for _, p := range ps {
			if name, _, _ := strings.Cut(p, "="); name == pkg {
				return true
			}
		}
	}
	return false
}

func matchAny(globs []string, s string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(g, s); ok {
			return true
		}
	}
	return false
}

// cacheName makes a [[cache]] name from a path: letters, digits and dashes.
func cacheName(p string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimPrefix(p, "/home/runner/")) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func quoteList(s []string) string {
	q := make([]string, len(s))
	for i, v := range s {
		q[i] = fmt.Sprintf("%q", v)
	}
	return strings.Join(q, ", ")
}
