package configsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	gh "github.com/orimovo/runner-warden/internal/github"
)

const inst = "my-ci"

// cfgText is a valid config whose token file is tok.
func cfgText(tok, budget string) string {
	return fmt.Sprintf(`prefix = "my-ci"

[github]
token_file = %q

[limits]
memory_budget = %q

[linux]
enabled = true

[[target]]
org = "acme"
`, tok, budget)
}

// fakeGH serves one file at one commit per call to set.
type fakeGH struct {
	mu      sync.Mutex
	sha     string
	files   map[string]string // path -> content
	err     error
	branch  string
	fetches int
}

func (f *fakeGH) set(sha, path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sha = sha
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[path] = content
}

func (f *fakeGH) CommitSHA(context.Context, string, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sha, f.err
}

func (f *fakeGH) GetFile(_ context.Context, _, _, p, ref string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	if ref != f.sha {
		return nil, "", fmt.Errorf("read at %s, want the resolved commit %s", ref, f.sha)
	}
	c, ok := f.files[p]
	if !ok {
		return nil, "", fmt.Errorf("get file: %w", gh.ErrNotFound)
	}
	return []byte(c), "blob", nil
}

func (f *fakeGH) DefaultBranch(context.Context, string, string) (string, error) {
	if f.branch == "" {
		return "main", nil
	}
	return f.branch, nil
}

type env struct {
	dir, tok, live string
	gh             *fakeGH
	restarts       []string
	s              *Syncer
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{dir: dir, tok: filepath.Join(dir, "token"), live: filepath.Join(dir, "config.toml"), gh: &fakeGH{}}
	if err := os.WriteFile(e.tok, []byte("tkn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.live, []byte(cfgText(e.tok, "22GiB")), 0o600); err != nil {
		t.Fatal(err)
	}
	old := configPath
	configPath = func(string) string { return e.live }
	t.Cleanup(func() { configPath = old })
	e.newSyncer(t)
	return e
}

func (e *env) newSyncer(t *testing.T) {
	t.Helper()
	cur, err := config.Load(e.live)
	if err != nil {
		t.Fatal(err)
	}
	e.s = New(Options{
		Instance:  inst,
		Current:   cur,
		Log:       slog.New(slog.DiscardHandler),
		NewGitHub: func(string) (GitHub, error) { return e.gh, nil },
		LinkToken: func() string { return "" },
		Restart:   func(r string) { e.restarts = append(e.restarts, r) },
	})
}

func (e *env) link(t *testing.T) {
	t.Helper()
	if err := SaveSource(inst, Source{Repo: "acme/infra", Path: "ci/config.toml", Ref: "main"}); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // test temp files
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnlinkedIsOff(t *testing.T) {
	e := setup(t)
	if st := e.s.Check(context.Background()); st.Result != ResultOff || st.Linked() {
		t.Fatalf("status %+v", st)
	}
	if e.gh.fetches != 0 {
		t.Fatal("fetched with no link")
	}
}

func TestSameFileIsInSync(t *testing.T) {
	e := setup(t)
	e.link(t)
	e.gh.set("aaaaaaaa1", "ci/config.toml", read(t, e.live))
	st := e.s.Check(context.Background())
	if st.Result != ResultInSync || st.Commit != "aaaaaaaa1" || len(e.restarts) != 0 {
		t.Fatalf("status %+v restarts %v", st, e.restarts)
	}
	if _, err := os.Stat(LastGoodPath(inst)); err == nil {
		t.Fatal("last good written with nothing applied")
	}
}

func TestNewVersionAppliesKeepsLastGoodAndRestarts(t *testing.T) {
	e := setup(t)
	e.link(t)
	before := read(t, e.live)
	next := cfgText(e.tok, "20GiB")
	e.gh.set("bbbbbbbb2", "ci/config.toml", next)
	st := e.s.Check(context.Background())
	if st.Result != ResultRestarting || st.Pending != "bbbbbbbb2" || len(e.restarts) != 1 {
		t.Fatalf("status %+v restarts %v", st, e.restarts)
	}
	if read(t, e.live) != next || read(t, LastGoodPath(inst)) != before {
		t.Fatal("live or last good config wrong")
	}
	// The restart proves it: Starting counts, Started confirms.
	log := slog.New(slog.DiscardHandler)
	Starting(inst, log)
	Started(inst, log)
	got, _ := LoadStatus(inst)
	if got.Commit != "bbbbbbbb2" || got.Pending != "" || got.Result != ResultApplied {
		t.Fatalf("after start %+v", got)
	}
}

func TestFormattingOnlyChangeNeedsNoRestart(t *testing.T) {
	e := setup(t)
	e.link(t)
	next := "# kept in GitHub\n" + read(t, e.live)
	e.gh.set("cccccccc3", "ci/config.toml", next)
	st := e.s.Check(context.Background())
	if st.Result != ResultApplied || st.Commit != "cccccccc3" || len(e.restarts) != 0 {
		t.Fatalf("status %+v restarts %v", st, e.restarts)
	}
	if read(t, e.live) != next {
		t.Fatal("file not written")
	}
}

func TestInvalidVersionIsRejectedOnce(t *testing.T) {
	e := setup(t)
	e.link(t)
	before := read(t, e.live)
	e.gh.set("dddddddd4", "ci/config.toml", before+"\nbogus_key = 1\n")
	st := e.s.Check(context.Background())
	if st.Result != ResultRejected || st.Rejected != "dddddddd4" || !strings.Contains(st.Error, "unknown config keys") {
		t.Fatalf("status %+v", st)
	}
	if read(t, e.live) != before || len(e.restarts) != 0 {
		t.Fatal("live config touched")
	}
	fetches := e.gh.fetches
	e.s.Check(context.Background())
	if e.gh.fetches != fetches {
		t.Fatal("a rejected commit was read again")
	}
	// A fix in a new commit goes through.
	e.gh.set("eeeeeeee5", "ci/config.toml", cfgText(e.tok, "21GiB"))
	if st := e.s.Check(context.Background()); st.Result != ResultRestarting || st.Rejected != "" {
		t.Fatalf("after fix %+v", st)
	}
}

func TestGuardsRefuseUnsafeChanges(t *testing.T) {
	e := setup(t)
	cur, _ := config.Load(e.live)
	cases := map[string]string{
		"prefix":     strings.Replace(cfgText(e.tok, "22GiB"), `prefix = "my-ci"`, "prefix = \"my-ci\"\ninstance = \"other\"", 1),
		"token":      cfgText(filepath.Join(e.dir, "missing"), "22GiB"),
		"state dir":  strings.Replace(cfgText(e.tok, "22GiB"), "[github]", "state_dir = \"/srv/x\"\n\n[github]", 1),
		"not a toml": "prefix = ",
		"bad budget": cfgText(e.tok, "lots"),
	}
	for name, text := range cases {
		if _, err := Validate([]byte(text), cur, inst); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Validate([]byte(cfgText(e.tok, "8GiB")), cur, inst); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
}

func TestFetchErrorKeepsLiveConfig(t *testing.T) {
	e := setup(t)
	e.link(t)
	e.gh.err = fmt.Errorf("resolve main: %w", gh.ErrNotFound)
	st := e.s.Check(context.Background())
	if st.Result != ResultError || !strings.Contains(st.Error, "cannot read it") {
		t.Fatalf("status %+v", st)
	}
}

func TestFailedStartRollsBack(t *testing.T) {
	e := setup(t)
	e.link(t)
	before := read(t, e.live)
	e.gh.set("ffffffff6", "ci/config.toml", cfgText(e.tok, "20GiB"))
	e.s.Check(context.Background())
	log := slog.New(slog.DiscardHandler)
	Starting(inst, log)
	if !Failed(inst, errors.New("prepare linux backend: boom"), log) {
		t.Fatal("no rollback")
	}
	if read(t, e.live) != before {
		t.Fatal("last good config not restored")
	}
	st, _ := LoadStatus(inst)
	if st.Result != ResultRolledBack || st.Rejected != "ffffffff6" || st.Pending != "" {
		t.Fatalf("status %+v", st)
	}
	// The next check leaves the rolled-back commit alone...
	e.newSyncer(t)
	if st := e.s.Check(context.Background()); st.Result != ResultRolledBack || read(t, e.live) != before {
		t.Fatalf("re-applied a rolled-back commit: %+v", st)
	}
	// ...until a person asks for a retry.
	if st := e.s.CheckNow(context.Background(), SyncRequest{Retry: true}); st.Result != ResultRestarting {
		t.Fatalf("retry %+v", st)
	}
	// With nothing pending a failure is just an error.
	Started(inst, log)
	if Failed(inst, errors.New("x"), log) {
		t.Fatal("rolled back a proven config")
	}
}

// A version applied while the service was still starting with the old config
// is not blamed for that start failing.
func TestFailureOfOldConfigKeepsNewVersion(t *testing.T) {
	e := setup(t)
	e.link(t)
	before := read(t, e.live)
	log := slog.New(slog.DiscardHandler)
	Starting(inst, log)
	e.gh.set("ffffffff7", "ci/config.toml", cfgText(e.tok, "20GiB"))
	e.s.Check(context.Background())
	if Failed(inst, errors.New("boom"), log) {
		t.Fatal("rolled back a version that was never started")
	}
	st, _ := LoadStatus(inst)
	if st.Pending != "ffffffff7" || st.Rejected != "" || read(t, e.live) == before {
		t.Fatalf("new version dropped: %+v", st)
	}
	// Once it has had its own start, its failure does roll back.
	Starting(inst, log)
	if !Failed(inst, errors.New("boom"), log) || read(t, e.live) != before {
		t.Fatal("no rollback")
	}
}

func TestCrashLoopRollsBack(t *testing.T) {
	e := setup(t)
	e.link(t)
	before := read(t, e.live)
	e.gh.set("99999999a", "ci/config.toml", cfgText(e.tok, "20GiB"))
	e.s.Check(context.Background())
	log := slog.New(slog.DiscardHandler)
	for range MaxAttempts { // each start dies without reporting
		Starting(inst, log)
	}
	if read(t, e.live) == before {
		t.Fatal("rolled back too early")
	}
	Starting(inst, log)
	if read(t, e.live) != before {
		t.Fatal("not rolled back after repeated crashes")
	}
}

func TestHandEditIsReplaced(t *testing.T) {
	e := setup(t)
	e.link(t)
	text := read(t, e.live)
	e.gh.set("12345678b", "ci/config.toml", text)
	e.s.Check(context.Background())
	if err := os.WriteFile(e.live, []byte(cfgText(e.tok, "4GiB")), 0o600); err != nil {
		t.Fatal(err)
	}
	st := e.s.Check(context.Background())
	if !st.LocalEdit || read(t, e.live) != text {
		t.Fatalf("hand edit kept: %+v", st)
	}
}

func TestLinkPreviewThenLink(t *testing.T) {
	e := setup(t)
	e.gh.branch = "trunk"
	e.gh.set("abcdef012", "ci/config.toml", cfgText(e.tok, "20GiB"))
	resp := e.s.Link(context.Background(), LinkRequest{Repo: "acme/infra", Path: "ci/config.toml", DryRun: true})
	if resp.Error != "" || resp.Source.Ref != "trunk" || !strings.Contains(resp.Diff, `+ memory_budget = "20GiB"`) {
		t.Fatalf("preview %+v", resp)
	}
	if src, _ := LoadSource(inst); src != nil {
		t.Fatal("a preview saved the link")
	}
	resp = e.s.Link(context.Background(), LinkRequest{Repo: "acme/infra", Path: "ci/config.toml", Ref: "trunk"})
	if resp.Error != "" || resp.Status.Result != ResultRestarting {
		t.Fatalf("link %+v", resp)
	}
	if src, _ := LoadSource(inst); src == nil || src.Ref != "trunk" {
		t.Fatalf("link not saved: %+v", src)
	}
	resp = e.s.Link(context.Background(), LinkRequest{Off: true})
	if src, _ := LoadSource(inst); src != nil || resp.Status.Result != ResultOff {
		t.Fatal("not unlinked")
	}
}

func TestLinkRefusesInvalidFile(t *testing.T) {
	e := setup(t)
	e.gh.set("abcdef013", "ci/config.toml", "nope = 1")
	resp := e.s.Link(context.Background(), LinkRequest{Repo: "acme/infra", Path: "ci/config.toml"})
	if resp.Error == "" {
		t.Fatal("linked an invalid file")
	}
	if src, _ := LoadSource(inst); src != nil {
		t.Fatal("link saved")
	}
}

func TestSourceValidate(t *testing.T) {
	good := Source{Repo: "acme/infra", Path: "home-ci/runner-warden/config.toml", Ref: "main"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []Source{
		{Repo: "acme", Path: "a.toml", Ref: "main"},
		{Repo: "acme/infra", Path: "/etc/a.toml", Ref: "main"},
		{Repo: "acme/infra", Path: "../a.toml", Ref: "main"},
		{Repo: "acme/infra", Path: "a.yml", Ref: "main"},
		{Repo: "acme/infra", Path: "a.toml", Ref: "-x"},
		{Repo: "acme/infra", Path: "a.toml", Ref: "a..b"},
		{Repo: "acme/infra", Path: "a.toml", Ref: "main", Interval: config.Duration(1e9)},
	}
	for _, s := range bad {
		if s.Validate() == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

func TestDiff(t *testing.T) {
	if Diff("a\nb\n", "a\nb\n") != "" {
		t.Fatal("diff of equal text")
	}
	d := Diff("a\nb\nc\nd\n", "a\nB\nc\nd\n")
	want := "@@ line 1\n  a\n- b\n+ B\n  c\n"
	if d != want {
		t.Fatalf("got %q want %q", d, want)
	}
}

// After the restart a new syncer is made before the start is proven: once
// the service is up, the syncer must say applied and check GitHub again,
// not stay "restarting" for good.
func TestSyncerStartedClearsItsPendingCommit(t *testing.T) {
	e := setup(t)
	e.link(t)
	e.gh.set("aaaaaaaa7", "ci/config.toml", cfgText(e.tok, "20GiB"))
	if st := e.s.Check(context.Background()); st.Result != ResultRestarting {
		t.Fatalf("apply %+v", st)
	}
	Starting(inst, slog.New(slog.DiscardHandler))
	e.newSyncer(t) // the restarted service's syncer
	e.s.Started()
	if st := e.s.Status(); st.Pending != "" || st.Result != ResultApplied || st.Commit != "aaaaaaaa7" {
		t.Fatalf("after start: %+v", st)
	}
	e.gh.set("bbbbbbbb8", "ci/config.toml", cfgText(e.tok, "19GiB"))
	if st := e.s.Check(context.Background()); st.Result != ResultRestarting || st.Pending != "bbbbbbbb8" {
		t.Fatalf("the next commit was not applied: %+v", st)
	}
	if st, _ := LoadStatus(inst); st.Pending != "bbbbbbbb8" {
		t.Fatalf("saved %+v", st)
	}
}

func TestSyncRetriesWithRenewedGitHubLink(t *testing.T) {
	e := setup(t)
	e.link(t)
	e.gh.set("aaaaaaaa1", "ci/config.toml", read(t, e.live))
	token := "expired"
	e.s.o.LinkToken = func() string { return token }
	e.s.o.NewGitHub = func(got string) (GitHub, error) {
		if got != "renewed" {
			return &fakeGH{err: errors.New("401 Bad credentials")}, nil
		}
		return e.gh, nil
	}
	if st := e.s.Check(t.Context()); st.Result != ResultError || !strings.Contains(st.Error, "401") {
		t.Fatalf("expected authentication failure, got %+v", st)
	}
	token = "renewed"
	if st := e.s.Check(t.Context()); st.Result != ResultInSync || st.Error != "" || st.Commit != "aaaaaaaa1" {
		t.Fatalf("sync after renewing link: %+v", st)
	}
}
