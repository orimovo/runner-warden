// Package depmap maps what each repo's workflows bring onto the runners:
// Docker images, volumes, host folders, caches, tool versions and apt
// packages. It reads workflow files only and never changes anything. Map
// groups the uses across repos and runners so overlap shows, and Suggest
// turns overlap into runner-warden config that would serve it once.
package depmap

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kind is what a dependency is.
type Kind string

// The kinds of dependency.
const (
	Image   Kind = "image"   // a Docker image: container:, services:, docker://, docker run/pull
	Volume  Kind = "volume"  // a named Docker volume
	Folder  Kind = "folder"  // a host folder bind-mounted into a container
	Cache   Kind = "cache"   // a path kept by actions/cache
	Tool    Kind = "tool"    // a tool version set up by a setup-* action
	Package Kind = "package" // an apt package installed in a step
)

// Kinds is the display order.
var Kinds = []Kind{Image, Volume, Folder, Cache, Tool, Package}

// Runner classes a job's runs-on.
const (
	RunnerLinux   = "linux"   // this instance's Linux runners
	RunnerMacOS   = "macos"   // this instance's Mac runners
	RunnerWindows = "windows" // this instance's Windows runners
	RunnerHosted  = "hosted"  // GitHub-hosted (ubuntu-latest, ...)
	RunnerExpr    = "expr"    // runs-on is an expression; unknown until run
	RunnerOther   = "other"   // another self-hosted runner
)

// Use is one dependency in one job.
type Use struct {
	Kind   Kind   `json:"kind"`
	Name   string `json:"name"`
	Repo   string `json:"repo"` // owner/name
	File   string `json:"file"`
	Job    string `json:"job"`
	Runner string `json:"runner"`
	Via    string `json:"via"` // container, service, step, run, actions/cache, setup-node, ...
}

type workflow struct {
	Jobs map[string]wfJob `yaml:"jobs"`
}

type wfJob struct {
	RunsOn    yaml.Node            `yaml:"runs-on"`
	Container yaml.Node            `yaml:"container"`
	Services  map[string]yaml.Node `yaml:"services"`
	Steps     []wfStep             `yaml:"steps"`
	Strategy  struct {
		Matrix map[string]yaml.Node `yaml:"matrix"`
	} `yaml:"strategy"`
}

type wfStep struct {
	Uses string               `yaml:"uses"`
	Run  string               `yaml:"run"`
	With map[string]yaml.Node `yaml:"with"`
}

// Analyze lists the dependencies in one workflow file. prefix is the
// instance's label prefix, which tells its runners from others.
func Analyze(src []byte, repo, file, prefix string) ([]Use, error) {
	var wf workflow
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	names := make([]string, 0, len(wf.Jobs))
	for n := range wf.Jobs {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []Use
	for _, name := range names {
		j := wf.Jobs[name]
		runners := runnersOf(j, prefix)
		add := func(k Kind, n, via string) {
			if n = strings.TrimSpace(n); n == "" {
				return
			}
			for _, r := range runners {
				out = append(out, Use{Kind: k, Name: n, Repo: repo, File: file, Job: name, Runner: r, Via: via})
			}
		}
		img, vols := containerSpec(j.Container)
		add(Image, img, "container")
		for _, v := range vols {
			addMount(add, v, "container")
		}
		svcs := make([]string, 0, len(j.Services))
		for s := range j.Services {
			svcs = append(svcs, s)
		}
		sort.Strings(svcs)
		for _, s := range svcs {
			img, vols := containerSpec(j.Services[s])
			add(Image, img, "service")
			for _, v := range vols {
				addMount(add, v, "service")
			}
		}
		for _, st := range j.Steps {
			stepUses(st, add)
			if st.Run != "" {
				runUses(st.Run, add)
			}
		}
	}
	return out, nil
}

var matrixRef = regexp.MustCompile(`^\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}$`)

// runnersOf classes a job's runs-on. runs-on: ${{ matrix.os }} over a
// literal list gives one class per distinct entry.
func runnersOf(j wfJob, prefix string) []string {
	if j.RunsOn.Kind == yaml.ScalarNode {
		if m := matrixRef.FindStringSubmatch(j.RunsOn.Value); m != nil {
			if v, ok := j.Strategy.Matrix[m[1]]; ok && v.Kind == yaml.SequenceNode {
				var out []string
				for _, c := range v.Content {
					if r := classify(*c, prefix); !slices.Contains(out, r) {
						out = append(out, r)
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
	}
	return []string{classify(j.RunsOn, prefix)}
}

// classify reads runs-on: a label, a list of labels, or {group, labels}.
func classify(n yaml.Node, prefix string) string {
	var labels []string
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		switch n.Kind {
		case yaml.ScalarNode:
			labels = append(labels, n.Value)
		case yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == "labels" {
					walk(n.Content[i+1])
				}
			}
		}
	}
	walk(&n)
	if len(labels) == 0 {
		return RunnerOther
	}
	for _, l := range labels {
		if strings.Contains(l, "${{") {
			return RunnerExpr
		}
	}
	if prefix != "" {
		for _, l := range labels {
			switch l {
			case prefix + "-linux", prefix:
				return RunnerLinux
			case prefix + "-macos":
				return RunnerMacOS
			case prefix + "-windows":
				return RunnerWindows
			}
		}
	}
	for _, l := range labels {
		if l == "self-hosted" {
			return RunnerOther
		}
	}
	for _, l := range labels {
		if hostedLabel.MatchString(l) {
			return RunnerHosted
		}
	}
	return RunnerOther
}

var hostedLabel = regexp.MustCompile(`^(ubuntu|windows|macos)-[0-9a-z.\-]+$`)

// containerSpec reads container: or a service: an image string, or a map
// with image and volumes.
func containerSpec(n yaml.Node) (image string, volumes []string) {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Value, nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i].Value, n.Content[i+1]
			switch k {
			case "image":
				image = v.Value
			case "volumes":
				for _, c := range v.Content {
					volumes = append(volumes, c.Value)
				}
			}
		}
	}
	return image, volumes
}

// addMount records a "src:dst[:mode]" mount: a host folder when src is a
// path, else a named volume.
func addMount(add func(Kind, string, string), spec, via string) {
	if strings.Contains(spec, "${{") {
		return
	}
	src, _, ok := strings.Cut(spec, ":")
	if !ok {
		return // an anonymous volume: nothing outlives the job
	}
	home := strings.HasPrefix(src, "$HOME/") || strings.HasPrefix(src, "${HOME}/")
	switch {
	case strings.HasPrefix(src, "."), strings.Contains(src, "$") && !home:
		// The workspace or another variable: per job, or unknown here.
	case strings.HasPrefix(src, "/"), strings.HasPrefix(src, "~"), home:
		add(Folder, src, via)
	default:
		add(Volume, src, via)
	}
}

// setupInputs is each setup action's version input.
var setupInputs = map[string]string{
	"actions/setup-node":          "node-version",
	"actions/setup-python":        "python-version",
	"actions/setup-go":            "go-version",
	"actions/setup-java":          "java-version",
	"actions/setup-dotnet":        "dotnet-version",
	"ruby/setup-ruby":             "ruby-version",
	"subosito/flutter-action":     "flutter-version",
	"dart-lang/setup-dart":        "sdk",
	"gradle/actions/setup-gradle": "gradle-version",
	"hashicorp/setup-terraform":   "terraform_version",
	"pnpm/action-setup":           "version",
}

func stepUses(st wfStep, add func(Kind, string, string)) {
	uses := strings.TrimSpace(st.Uses)
	if uses == "" {
		return
	}
	if img, ok := strings.CutPrefix(uses, "docker://"); ok {
		add(Image, img, "step")
		return
	}
	action, _, _ := strings.Cut(uses, "@")
	switch action {
	case "actions/cache", "actions/cache/restore", "actions/cache/save":
		if p, ok := st.With["path"]; ok {
			for _, line := range strings.Split(p.Value, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "!") || strings.Contains(line, "${{") {
					continue
				}
				add(Cache, line, "actions/cache")
			}
		}
		return
	}
	in, ok := setupInputs[action]
	if !ok {
		return
	}
	tool := path.Base(strings.TrimPrefix(action, "actions/"))
	tool = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(tool, "setup-"), "-action"), "action-")
	switch action {
	case "subosito/flutter-action":
		tool = "flutter"
	case "pnpm/action-setup":
		tool = "pnpm"
	case "gradle/actions/setup-gradle":
		tool = "gradle"
	}
	v, ok := st.With[in]
	if !ok || v.Kind != yaml.ScalarNode || v.Value == "" {
		if f, ok := st.With[strings.Replace(in, "-version", "-version-file", 1)]; ok && f.Value != "" {
			add(Tool, tool+" (from "+f.Value+")", action)
			return
		}
		add(Tool, tool, action)
		return
	}
	for _, line := range strings.Split(v.Value, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.Contains(line, "${{") {
			add(Tool, tool+" "+line, action)
		} else if line != "" {
			add(Tool, tool+" (matrix)", action)
		}
	}
}

var (
	dockerCmd = regexp.MustCompile(`\bdocker\s+(?:container\s+)?(run|pull|create)\b`)
	cmdSep    = regexp.MustCompile(`&&|\|\||;|\|`)
	aptCmd    = regexp.MustCompile(`\bapt(?:-get)?\s+(?:-\S+\s+)*install\b`)
)

// dockerValueFlags take the next word as their value.
var dockerValueFlags = map[string]bool{
	"-v": true, "--volume": true, "-e": true, "--env": true, "--env-file": true, "--name": true,
	"-w": true, "--workdir": true, "--network": true, "--net": true, "-p": true, "--publish": true,
	"--mount": true, "--entrypoint": true, "-u": true, "--user": true, "--platform": true,
	"-l": true, "--label": true, "--cpus": true, "-m": true, "--memory": true, "--add-host": true,
	"--pull": true, "--gpus": true, "--device": true, "--tmpfs": true, "--shm-size": true,
	"--ulimit": true, "--cap-add": true, "--cap-drop": true, "--security-opt": true,
	"--restart": true, "-h": true, "--hostname": true, "--log-driver": true, "--ipc": true,
	"--pid": true, "--cidfile": true, "--volumes-from": true, "--dns": true, "--stop-signal": true,
	"--health-cmd": true, "--memory-swap": true, "--cpuset-cpus": true, "--group-add": true,
}

// runUses reads a run: script for docker run/pull and apt installs.
func runUses(script string, add func(Kind, string, string)) {
	script = strings.ReplaceAll(script, "\\\n", " ")
	for _, line := range strings.Split(script, "\n") {
		for _, cmd := range splitCommands(line) {
			if m := dockerCmd.FindStringSubmatchIndex(cmd); m != nil {
				dockerArgs(strings.Fields(cmd[m[1]:]), cmd[m[2]:m[3]] != "pull", add)
			}
			if m := aptCmd.FindStringIndex(cmd); m != nil {
				for _, w := range strings.Fields(cmd[m[1]:]) {
					if strings.HasPrefix(w, "-") || strings.ContainsAny(w, "$`'\"(){}<>*") {
						continue
					}
					add(Package, w, "run")
				}
			}
		}
	}
}

// splitCommands cuts a line at && || ; and |.
func splitCommands(line string) []string {
	return cmdSep.Split(line, -1)
}

func dockerArgs(words []string, run bool, add func(Kind, string, string)) {
	for i := 0; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") {
			if !strings.ContainsAny(w, "$`'\"") {
				add(Image, w, "run")
			}
			return
		}
		flag, val, hasVal := strings.Cut(w, "=")
		if !dockerValueFlags[flag] {
			continue
		}
		if !hasVal {
			if i+1 >= len(words) {
				return
			}
			i++
			val = words[i]
		}
		if run && (flag == "-v" || flag == "--volume") {
			addMount(add, strings.Trim(val, `"'`), "run")
		}
	}
}
