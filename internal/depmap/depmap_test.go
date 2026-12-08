package depmap

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
)

const ciA = `
on: push
jobs:
  test:
    runs-on: rw-linux
    container:
      image: node:20
      volumes:
        - /opt/shared/models:/models
        - npmcache:/root/.npm
    services:
      db:
        image: docker.io/library/postgres:16
    steps:
      - uses: actions/setup-node@v5
        with:
          node-version: 20
      - uses: actions/cache@v5
        with:
          path: |
            ~/.npm
            /home/runner/.cache/playwright
            !~/.npm/_logs
      - run: |
          sudo apt-get update && sudo apt-get install -y --no-install-recommends \
            libgtk-3-dev ninja-build
          docker run --rm -v "$PWD:/src" -v /opt/shared/models:/m -e A=1 --name x ghcr.io/acme/tool:2 build
  hosted:
    runs-on: ubuntu-latest
    steps:
      - uses: docker://alpine:3.20
  mac:
    runs-on: [self-hosted, rw-macos]
    steps:
      - uses: subosito/flutter-action@v2
        with:
          flutter-version: ${{ matrix.v }}
  each:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, rw-linux, macos-15]
    steps:
      - uses: docker://busybox:1
`

const ciB = `
jobs:
  build:
    runs-on: ${{ inputs.runner }}
    steps:
      - run: docker pull postgres:16
  lint:
    runs-on: { group: x, labels: [rw-linux] }
    services:
      db: postgres:16
    steps:
      - uses: actions/setup-node@v5
        with: { node-version: 20 }
      - uses: actions/cache/restore@v5
        with:
          path: ~/.cache/playwright
      - run: apt install -y ninja-build && echo ok
      - run: docker run -v npmcache:/x busybox true
`

func uses(t *testing.T, src, repo string) []Use {
	t.Helper()
	u, err := Analyze([]byte(src), repo, ".github/workflows/ci.yml", "rw")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func has(us []Use, k Kind, name, runner string) bool {
	for _, u := range us {
		if u.Kind == k && u.Name == name && (runner == "" || u.Runner == runner) {
			return true
		}
	}
	return false
}

func TestAnalyze(t *testing.T) {
	us := uses(t, ciA, "o/a")
	for _, c := range []struct {
		k            Kind
		name, runner string
	}{
		{Image, "node:20", RunnerLinux},
		{Image, "docker.io/library/postgres:16", RunnerLinux},
		{Image, "ghcr.io/acme/tool:2", RunnerLinux},
		{Image, "alpine:3.20", RunnerHosted},
		{Folder, "/opt/shared/models", RunnerLinux},
		{Volume, "npmcache", RunnerLinux},
		{Cache, "~/.npm", RunnerLinux},
		{Cache, "/home/runner/.cache/playwright", RunnerLinux},
		{Tool, "node 20", RunnerLinux},
		{Tool, "flutter (matrix)", RunnerMacOS},
		{Package, "libgtk-3-dev", RunnerLinux},
		{Package, "ninja-build", RunnerLinux},
	} {
		if !has(us, c.k, c.name, c.runner) {
			t.Errorf("missing %s %q on %s in %+v", c.k, c.name, c.runner, us)
		}
	}
	for _, u := range us {
		if strings.HasPrefix(u.Name, "!") || strings.Contains(u.Name, "$PWD") || u.Name == "update" || u.Name == "build" {
			t.Errorf("should not list %+v", u)
		}
	}
	if !has(us, Image, "busybox:1", RunnerHosted) || !has(us, Image, "busybox:1", RunnerLinux) {
		t.Errorf("matrix.os expands: %+v", us)
	}
	b := uses(t, ciB, "o/b")
	if !has(b, Image, "postgres:16", RunnerExpr) || !has(b, Image, "postgres:16", RunnerLinux) || !has(b, Image, "busybox", "") {
		t.Errorf("%+v", b)
	}
}

func TestMapAndSuggest(t *testing.T) {
	all := append(uses(t, ciA, "o/a"), uses(t, ciB, "o/b")...)
	es := Map(all)
	find := func(k Kind, n string) Entry {
		for _, e := range es {
			if e.Kind == k && e.Name == n {
				return e
			}
		}
		t.Fatalf("no %s %q in %+v", k, n, es)
		return Entry{}
	}
	pg := find(Image, "postgres:16")
	if !pg.Overlap || !slices.Equal(pg.Repos, []string{"o/a", "o/b"}) || !slices.Contains(pg.Runners, RunnerExpr) {
		t.Errorf("%+v", pg)
	}
	if e := find(Cache, "~/.cache/playwright"); !e.Overlap || len(e.OwnLinuxRepos) != 2 {
		t.Errorf("the same path spelled /home/runner/ and ~/ is one entry: %+v", e)
	}
	if e := find(Image, "node:20"); e.Overlap {
		t.Errorf("%+v", e)
	}
	if es[0].Kind != Image || !es[0].Overlap {
		t.Errorf("images first, shared first: %+v", es[0])
	}

	s := Suggest(es, Config{AutoCacheScope: "repo", VolumeGC: true})
	titles := map[string]Suggestion{}
	for _, x := range s {
		titles[x.Title] = x
	}
	if x, ok := titles["Share tool and package caches across repos"]; !ok || !strings.Contains(x.Snippet, `scope = "org"`) {
		t.Errorf("auto_cache: %+v", s)
	}
	if x, ok := titles["Keep ~/.cache/playwright as a shared cache"]; !ok || !strings.Contains(x.Snippet, `container_path = "/home/runner/.cache/playwright"`) {
		t.Errorf("cache: %+v", s)
	}
	if x, ok := titles["Build the packages several repos install into one runner image"]; !ok ||
		!strings.Contains(x.Snippet, `packages = ["ninja-build"]`) || !strings.Contains(x.Snippet, `match = "o/b/*/*"`) || !strings.Contains(x.Snippet, `mem = "4GiB"`) {
		t.Errorf("build: %+v", s)
	} else if strings.Contains(x.Snippet, "libgtk") {
		t.Errorf("one repo's package is not shared: %s", x.Snippet)
	}
	if x, ok := titles["Keep the volumes several repos share"]; !ok || !strings.Contains(x.Snippet, `"npmcache"`) {
		t.Errorf("volumes: %+v", s)
	}

	// Already served: org scope, the cache, the build and the keep.
	s = Suggest(es, Config{
		AutoCacheScope: "org", VolumeGC: true, VolumeKeep: []string{"npm*"},
		Caches: []CacheDir{{Name: "pw", HostPath: "/x", ContainerPath: "/home/runner/.cache/playwright"}},
		Builds: map[string][]string{"desktop": {"ninja-build=1.11"}},
	})
	if len(s) != 0 {
		t.Errorf("everything is configured: %+v", s)
	}
}

func TestSkipActionsCacheWhenAutoCacheShares(t *testing.T) {
	es := Map([]Use{
		{Kind: Cache, Name: "~/.npm", Repo: "o/a", Runner: RunnerLinux},
		{Kind: Cache, Name: "$HOME/.npm", Repo: "o/b", Runner: RunnerLinux},
	})
	s := Suggest(es, Config{AutoCacheScope: "org"})
	if len(s) != 1 || s[0].File != "workflow" || !strings.Contains(s[0].Snippet, "RW_CACHE_DIR") {
		t.Fatalf("%+v", s)
	}
}

func TestHostedOverlapGetsNoSuggestion(t *testing.T) {
	es := Map([]Use{
		{Kind: Package, Name: "jq", Repo: "o/a", Runner: RunnerHosted},
		{Kind: Package, Name: "jq", Repo: "o/b", Runner: RunnerHosted},
	})
	if !es[0].Overlap {
		t.Fatal("still overlap")
	}
	if s := Suggest(es, Config{}); len(s) != 0 {
		t.Fatalf("%+v", s)
	}
}

type fakeGH struct{ files map[string]map[string]string }

func (f fakeGH) ListOrgRepos(context.Context, string) ([]gh.Repo, error) {
	return []gh.Repo{{Owner: "o", Name: "a", DefaultBranch: "main"}, {Owner: "o", Name: "b", DefaultBranch: "main"}, {Owner: "o", Name: "old", Archived: true}}, nil
}
func (f fakeGH) DefaultBranch(context.Context, string, string) (string, error) { return "main", nil }
func (f fakeGH) ListWorkflowFiles(_ context.Context, owner, repo, _ string) ([]gh.WorkflowFile, error) {
	var out []gh.WorkflowFile
	for p := range f.files[owner+"/"+repo] {
		if strings.HasPrefix(p, ".github/workflows/") {
			out = append(out, gh.WorkflowFile{Path: p})
		}
	}
	return out, nil
}
func (f fakeGH) GetFile(_ context.Context, owner, repo, p, _ string) ([]byte, string, error) {
	s, ok := f.files[owner+"/"+repo][p]
	if !ok {
		return nil, "", context.Canceled
	}
	return []byte(s), "sha", nil
}

func TestScan(t *testing.T) {
	g := fakeGH{files: map[string]map[string]string{
		"o/a": {".github/workflows/ci.yml": ciA, ".github/runner-warden.yml": "image: ghcr.io/o/ci:1\n"},
		"o/b": {".github/workflows/ci.yml": ciB, ".github/workflows/bad.yml": "jobs: ["},
	}}
	var last int
	r, err := Scan(context.Background(), ScanInput{Targets: []core.Target{{Owner: "o"}}, Prefix: "rw", GH: g, Progress: func(d, _ int) { last = max(last, d) }})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Repos, []string{"o/a", "o/b"}) || last != 2 {
		t.Fatalf("%v %d", r.Repos, last)
	}
	if !has(r.Uses, Image, "ghcr.io/o/ci:1", RunnerLinux) {
		t.Error("repo file image")
	}
	if len(r.Errors) != 1 || r.Errors[0].Repo != "o/b" {
		t.Errorf("%+v", r.Errors)
	}
	r, err = Scan(context.Background(), ScanInput{Targets: []core.Target{{Owner: "o"}}, Prefix: "rw", GH: g, Only: []string{"O/B"}})
	if err != nil || !slices.Equal(r.Repos, []string{"o/b"}) {
		t.Fatalf("%v %v", r, err)
	}
}
