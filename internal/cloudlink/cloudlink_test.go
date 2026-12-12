package cloudlink

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
)

type fakeHost struct {
	mu      sync.Mutex
	drained *bool
	cleaned [][]string
	plan    []core.CleanupHost
	after   []core.CleanupHost // the plan once a cleanup has run, if set
	slow    time.Duration      // how long a cleanup step takes after logging
	status  map[string]any
}

func (f *fakeHost) Status(context.Context) (any, error) {
	if f.status != nil {
		return f.status, nil
	}
	return map[string]any{"instance": "t"}, nil
}
func (f *fakeHost) CleanupPlan(context.Context) ([]core.CleanupHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.plan, nil
}
func (f *fakeHost) Cleanup(ctx context.Context, items, _ []string) ([]core.CleanupHost, error) {
	f.mu.Lock()
	f.cleaned = append(f.cleaned, items)
	if f.after != nil {
		f.plan = f.after
	}
	f.mu.Unlock()
	if len(items) == 1 && items[0] == "home-ci/images" {
		core.CmdLog(ctx, "docker image rm ghcr.io/orimovo/ci:old")
		core.CmdLog(ctx, "docker image rm node:20")
		f.mu.Lock()
		slow := f.slow
		f.mu.Unlock()
		time.Sleep(slow)
		return []core.CleanupHost{{Host: "home-ci", Freed: 7e9, Done: []string{"images"}}}, nil
	}
	return []core.CleanupHost{{Host: "home-ci", Done: []string{strings.TrimPrefix(items[0], "home-ci/")}}}, nil
}
func (f *fakeHost) MacCleanup(context.Context, string) (any, error) { return nil, nil }
func (f *fakeHost) Drain(on bool) error {
	f.mu.Lock()
	f.drained = &on
	f.mu.Unlock()
	return nil
}
func (f *fakeHost) KillRunner(context.Context, string) error    { return nil }
func (f *fakeHost) ConfigSync(context.Context) (any, error)     { return nil, nil }
func (f *fakeHost) Update(context.Context, string) (any, error) { return nil, nil }

func (f *fakeHost) GitHubLogin(_ context.Context, prompt func(string, int) error) (string, error) {
	if err := prompt("WXYZ-1234", 900); err != nil {
		return "", err
	}
	return "octocat", nil
}

var plan = []core.CleanupHost{{Host: "home-ci", Items: []core.CleanupItem{
	{ID: "images", Label: "unused Docker images", Bytes: 8e9, Class: core.CleanAuto},
	{ID: "volumes", Class: core.CleanReview},
	{ID: "vm:base", Class: core.CleanConfirm, Name: "macos-base"},
}}}

// fakeCloud is the service side of the protocol, enough to test the agent.
type fakeCloud struct {
	t        *testing.T
	key      string
	mu       sync.Mutex
	queue    []Command
	results  chan Result
	reports  chan Report
	progress chan Progress
	revoked  bool
	unlinked bool
	ask      bool     // answer the next report=1 poll with "report now"
	polls    []string // each poll's query
	logJob   string   // the job whose output report answers ask for
	enrols   []EnrolRequest
}

func newCloud(t *testing.T) (*fakeCloud, *httptest.Server) {
	fc := &fakeCloud{t: t, key: strings.Repeat("ab", 32), results: make(chan Result, 10), reports: make(chan Report, 10), progress: make(chan Progress, 20)}
	srv := httptest.NewServer(http.HandlerFunc(fc.serve))
	t.Cleanup(srv.Close)
	return fc, srv
}

func (fc *fakeCloud) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == PathEnrol {
		var er EnrolRequest
		_ = json.Unmarshal(body, &er)
		fc.mu.Lock()
		fc.enrols = append(fc.enrols, er)
		fc.mu.Unlock()
		if er.Code != "ABCD2345" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(EnrolResponse{HostID: "h1", Workspace: "w1", WorkspaceName: "orimovo", Token: "tok", Key: fc.key})
		return
	}
	fc.mu.Lock()
	revoked := fc.revoked
	fc.mu.Unlock()
	if revoked || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get(HeaderHost) != "h1" {
		http.Error(w, "revoked", http.StatusUnauthorized)
		return
	}
	ts, _ := strconv.ParseInt(r.Header.Get(HeaderTime), 10, 64)
	if r.Header.Get(HeaderSignature) != Sign(fc.key, RequestSigningBytes(r.Method, r.URL.Path, ts, body)) {
		fc.t.Errorf("bad request signature on %s", r.URL.Path)
		http.Error(w, "sig", http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case PathReport:
		var rep Report
		_ = json.Unmarshal(body, &rep)
		fc.reports <- rep
		fc.mu.Lock()
		job := fc.logJob
		fc.mu.Unlock()
		_ = json.NewEncoder(w).Encode(ReportResponse{IntervalSeconds: 10, LogJob: job})
	case PathCommands:
		fc.mu.Lock()
		fc.polls = append(fc.polls, r.URL.RawQuery)
		ask := fc.ask && r.URL.Query().Get("report") == "1"
		if ask {
			fc.ask = false
		}
		fc.mu.Unlock()
		if ask {
			_ = json.NewEncoder(w).Encode(CommandsResponse{Report: true})
			return
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			fc.mu.Lock()
			q := fc.queue
			fc.queue = nil
			fc.mu.Unlock()
			if len(q) > 0 {
				_ = json.NewEncoder(w).Encode(CommandsResponse{Commands: q})
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		_ = json.NewEncoder(w).Encode(CommandsResponse{})
	case PathResults:
		var res Result
		_ = json.Unmarshal(body, &res)
		fc.results <- res
	case PathProgress:
		var p Progress
		_ = json.Unmarshal(body, &p)
		fc.progress <- p
	case PathUnlink:
		fc.mu.Lock()
		fc.unlinked = true
		fc.mu.Unlock()
	}
}

func (fc *fakeCloud) send(c Command) {
	if c.HostID == "" {
		c.HostID = "h1"
	}
	if c.IssuedAt == 0 {
		c.IssuedAt = time.Now().Unix()
		c.ExpiresAt = c.IssuedAt + 120
	}
	c.Sign(fc.key)
	fc.mu.Lock()
	fc.queue = append(fc.queue, c)
	fc.mu.Unlock()
}

func (fc *fakeCloud) result(t *testing.T) Result {
	t.Helper()
	select {
	case r := <-fc.results:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no result")
		return Result{}
	}
}

func setup(t *testing.T, capability string) (*fakeCloud, *Agent, *fakeHost) {
	return setupWith(t, capability, &fakeHost{plan: plan}, nil)
}

func setupWith(t *testing.T, capability string, h *fakeHost, steps StepsFunc, opts ...func(*Agent)) (*fakeCloud, *Agent, *fakeHost) {
	dir := t.TempDir()
	old := configPath
	configPath = func(string) string { return filepath.Join(dir, "config.toml") }
	t.Cleanup(func() { configPath = old })
	fc, srv := newCloud(t)
	a := New("t", "v0.0.0-test", h, func() string { return capability }, nil)
	a.Steps = steps
	for _, o := range opts {
		o(a)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Loop(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, err := a.Link(context.Background(), "ABCD-1234", "x", ""); err == nil {
		t.Fatal("a wrong code linked")
	}
	if _, err := a.Link(context.Background(), srv.URL, "abcd-2345", "home-ci"); err != nil {
		t.Fatal(err)
	}
	select {
	case rep := <-fc.reports:
		if rep.Actions != capability || len(rep.Cleanup) != 1 || len(rep.Status) < 3 {
			t.Fatalf("first report: %+v", rep)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no report")
	}
	return fc, a, h
}

func TestLinkReportsAndRunsSignedCommands(t *testing.T) {
	fc, a, h := setup(t, config.CloudSafe)
	if in := a.Info(); !in.Linked || in.WorkspaceName != "orimovo" || in.HostName != "home-ci" {
		t.Fatalf("info: %+v", in)
	}
	fc.send(Command{ID: "c1", Action: ActDrain, Args: `{"on":true}`, Actor: "kyle"})
	if r := fc.result(t); !r.OK {
		t.Fatalf("drain: %+v", r)
	}
	h.mu.Lock()
	if h.drained == nil || !*h.drained {
		t.Fatal("not drained")
	}
	h.mu.Unlock()
	// The same command again is not run twice.
	fc.send(Command{ID: "c1", Action: ActDrain, Args: `{"on":false}`})
	fc.send(Command{ID: "c2", Action: ActCleanup, Args: `{"items":["home-ci/images","home-ci/volumes"]}`})
	if r := fc.result(t); r.CommandID != "c2" || !r.OK {
		t.Fatalf("cleanup: %+v", r)
	}
	h.mu.Lock()
	if !*h.drained || len(h.cleaned) != 2 {
		t.Fatalf("drained %v cleaned %v", *h.drained, h.cleaned)
	}
	h.mu.Unlock()
}

func TestSignedGitHubLogin(t *testing.T) {
	fc, _, _ := setup(t, config.CloudSafe)
	now := time.Now().Unix()
	forged := Command{ID: "forged", HostID: "h1", Action: ActGitHubLogin, IssuedAt: now, ExpiresAt: now + 60}
	forged.Sign(strings.Repeat("cd", 32))
	fc.mu.Lock()
	fc.queue = append(fc.queue, forged)
	fc.mu.Unlock()
	if r := fc.result(t); !r.Refused || !strings.Contains(r.Error, "signature") {
		t.Fatalf("forged login: %+v", r)
	}
	fc.send(Command{ID: "args", Action: ActGitHubLogin, Args: `{"token":"untrusted"}`})
	if r := fc.result(t); !r.Refused || strings.Contains(r.Error, "untrusted") {
		t.Fatalf("unexpected arguments: %+v", r)
	}
	if len(fc.progress) != 0 {
		t.Fatal("a refused login prompted the user")
	}

	fc.send(Command{ID: "login", Action: "github.login", Args: "{}"})
	r := fc.result(t)
	out, _ := json.Marshal(r.Output)
	if !r.OK || string(out) != `{"login":"octocat"}` || len(fc.progress) != 1 {
		t.Fatalf("login: %+v, prompts: %d", r, len(fc.progress))
	}
	if p := <-fc.progress; p.CommandID != "login" || p.UserCode != "WXYZ-1234" || p.ExpiresIn != 900 {
		t.Fatalf("prompt: %+v", p)
	}
}

func TestCleanupRunsItemByItemAndSendsProgress(t *testing.T) {
	old := progressEvery
	progressEvery = time.Hour // only the per-step sends
	t.Cleanup(func() { progressEvery = old })
	fc, _, h := setup(t, config.CloudSafe)
	// Listed out of the plan's order: they run in the plan's order.
	fc.send(Command{ID: "p1", Action: ActCleanup, Args: `{"items":["home-ci/volumes","home-ci/images"]}`})
	r := fc.result(t)
	if !r.OK {
		t.Fatalf("cleanup: %+v", r)
	}
	var got []Progress
	for len(fc.progress) > 0 {
		got = append(got, <-fc.progress)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 progress sends (before each step, then the end), got %+v", got)
	}
	if g := got[0]; g.CommandID != "p1" || g.Done != 0 || g.Total != 2 || g.TotalBytes != 8e9 || g.Current != "home-ci/images" || g.Label != "unused Docker images" {
		t.Errorf("first: %+v", g)
	}
	if g := got[1]; g.Done != 1 || g.Bytes != 8e9 || g.Freed != 7e9 || g.Current != "home-ci/volumes" || len(g.Steps) != 1 {
		t.Errorf("second: %+v", g)
	}
	if g := got[2]; g.Done != 2 || g.Current != "" || len(g.Steps) != 2 || g.Steps[1].Item != "home-ci/volumes" {
		t.Errorf("last: %+v", g)
	}
	if l := got[2].Steps[0].Lines; len(l) != 2 || l[0] != "docker image rm ghcr.io/orimovo/ci:old" {
		t.Errorf("the images step's commands: %q", l)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cleaned) != 2 || h.cleaned[0][0] != "home-ci/images" || h.cleaned[1][0] != "home-ci/volumes" {
		t.Fatalf("cleaned %v", h.cleaned)
	}
	out, _ := json.Marshal(r.Output)
	if !strings.Contains(string(out), `"freed":7000000000`) || !strings.Contains(string(out), `"done":["images","volumes"]`) {
		t.Errorf("merged output: %s", out)
	}
}

func TestRefusals(t *testing.T) {
	fc, _, h := setup(t, config.CloudSafe)
	now := time.Now().Unix()
	cases := []struct {
		c    Command
		want string
	}{
		{Command{ID: "r1", Action: ActDrain, IssuedAt: now - 300, ExpiresAt: now - 180}, "expired"},
		{Command{ID: "r2", Action: ActDrain, IssuedAt: now, ExpiresAt: now + 3600}, "lifetime"},
		{Command{ID: "r3", Action: ActDrain, HostID: "other"}, "another host"},
		{Command{ID: "r4", Action: "shell", Args: `{"cmd":"rm -rf /"}`}, "unknown action"},
		{Command{ID: "r5", Action: ActCleanup, Args: `{"items":["home-ci/vm:base"]}`}, "must be typed"},
		{Command{ID: "r6", Action: ActCleanup, Args: `{"items":["home-ci/vm:base"],"delete":["macos-base"]}`}, "confirm tier"},
		{Command{ID: "r7", Action: ActCleanup, Args: `{"items":["home-ci/nope"]}`}, "not in this host's cleanup plan"},
		{Command{ID: "r8", Action: ActDrain, Args: `{"on":true,"extra":1}`}, "bad arguments"},
	}
	for _, tc := range cases {
		fc.send(tc.c)
		r := fc.result(t)
		if r.OK || !r.Refused || !strings.Contains(r.Error, tc.want) {
			t.Errorf("%s: got %+v, want refusal with %q", tc.c.ID, r, tc.want)
		}
	}
	// A forged signature.
	c := Command{ID: "r9", HostID: "h1", Action: ActDrain, IssuedAt: now, ExpiresAt: now + 60}
	c.Sign(strings.Repeat("cd", 32))
	fc.mu.Lock()
	fc.queue = append(fc.queue, c)
	fc.mu.Unlock()
	if r := fc.result(t); !r.Refused || !strings.Contains(r.Error, "signature") {
		t.Errorf("forged: %+v", r)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.drained != nil || len(h.cleaned) != 0 {
		t.Fatalf("a refused command ran: drained %v cleaned %v", h.drained, h.cleaned)
	}
}

func TestCapability(t *testing.T) {
	for _, tc := range []struct {
		capability, tier string
		ok               bool
	}{
		{config.CloudReadOnly, TierRead, true}, {config.CloudReadOnly, TierAuto, false},
		{config.CloudSafe, TierReview, true}, {config.CloudSafe, TierConfirm, false},
		{"", TierConfirm, false}, {config.CloudAll, TierConfirm, true},
	} {
		if got := allowed(tc.capability, tc.tier); got != tc.ok {
			t.Errorf("allowed(%q, %q) = %v", tc.capability, tc.tier, got)
		}
	}
}

func TestReadOnlyRefusesDrainAndAllowsConfirm(t *testing.T) {
	fc, _, _ := setup(t, config.CloudReadOnly)
	fc.send(Command{ID: "login", Action: ActGitHubLogin})
	if r := fc.result(t); !r.Refused || len(fc.progress) != 0 {
		t.Fatalf("read-only login: %+v", r)
	}
	fc.send(Command{ID: "d", Action: ActDrain, Args: `{"on":true}`})
	if r := fc.result(t); !r.Refused || !strings.Contains(r.Error, "read-only") {
		t.Fatalf("%+v", r)
	}
	fc.send(Command{ID: "p", Action: ActCleanupPlan})
	if r := fc.result(t); !r.OK {
		t.Fatalf("plan: %+v", r)
	}
}

func TestAllRunsConfirmWithName(t *testing.T) {
	fc, _, h := setup(t, config.CloudAll)
	fc.send(Command{ID: "v", Action: ActCleanup, Args: `{"items":["home-ci/vm:base"],"delete":["macos-base"]}`})
	if r := fc.result(t); !r.OK {
		t.Fatalf("%+v", r)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cleaned) != 1 {
		t.Fatal("not run")
	}
}

func TestRevokedStopsAndUnlinkTellsCloud(t *testing.T) {
	fc, a, _ := setup(t, config.CloudSafe)
	fc.mu.Lock()
	fc.revoked = true
	fc.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for a.Info().Revoked == "" {
		if time.Now().After(deadline) {
			t.Fatal("not marked revoked")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fc.mu.Lock()
	fc.revoked = false
	fc.mu.Unlock()
	if err := a.Unlink(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.Info().Linked {
		t.Fatal("still linked")
	}
	if l, _ := Load("t"); l != nil {
		t.Fatal("link file kept")
	}
}

func TestLinkRefusesPlainHTTP(t *testing.T) {
	a := New("t", "v", &fakeHost{}, nil, nil)
	if _, err := a.Link(context.Background(), "http://example.com", "ABCD2345", ""); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("err = %v", err)
	}
}

// TestSigningVectors pins the signatures; the service's tests check the
// same values (docs/cloud-protocol.md).
func TestSigningVectors(t *testing.T) {
	k := strings.Repeat("ab", 32)
	if got := Sign(k, RequestSigningBytes("POST", "/agent/v1/report", 1796853600, []byte(`{"a":1}`))); got != "011431595532418d51264a7ddfbab8cb0efe6fbc0aee56527d584dbda71d3764" {
		t.Errorf("request signature %s", got)
	}
	c := Command{ID: "cmd_1", HostID: "h_1", Action: "drain", Args: `{"on":true}`, IssuedAt: 1796853600, ExpiresAt: 1796853720}
	c.Sign(k)
	if c.Signature != "76fd80e0a4a42f685a2cde52704d4d47547f18897dee7e830e3106dc1523cbbe" {
		t.Errorf("command signature %s", c.Signature)
	}
}

func TestCleanupStreamsCommandLinesWhileAStepRuns(t *testing.T) {
	old := progressEvery
	progressEvery = 20 * time.Millisecond
	t.Cleanup(func() { progressEvery = old })
	fc, _, h := setup(t, config.CloudSafe)
	h.mu.Lock()
	h.slow = 200 * time.Millisecond
	h.mu.Unlock()
	fc.send(Command{ID: "s1", Action: ActCleanup, Args: `{"items":["home-ci/images"]}`})
	if r := fc.result(t); !r.OK {
		t.Fatalf("cleanup: %+v", r)
	}
	mid := false
	for len(fc.progress) > 0 {
		p := <-fc.progress
		if p.Done == 0 && len(p.Lines) == 2 {
			mid = true
		}
	}
	if !mid {
		t.Fatal("no progress carried the running step's commands before it finished")
	}
}

func TestReportNowSendsRunningJobsSteps(t *testing.T) {
	// runner-warden's job ids are scale-set UUIDs, not GitHub's: each job is
	// found in its run's jobs by the runner that took it.
	h := &fakeHost{plan: plan, status: map[string]any{"scheduler": map[string]any{"lanes": []any{
		map[string]any{"name": "orimovo/linux/l1", "jobs": []any{
			map[string]any{"job_id": "1f916a44-aaaa", "owner": "orimovo", "repo": "flowide", "name": "check", "runner": "rw-l1-b1", "run_id": 7, "state": "running"},
			map[string]any{"job_id": "2c0d-bbbb", "owner": "orimovo", "repo": "flowide", "name": "check", "runner": "rw-l2-c2", "run_id": 7, "state": "starting"},
			map[string]any{"job_id": "3e1f-cccc", "owner": "orimovo", "repo": "flowide", "name": "web", "run_id": 7, "state": "held"},
		}},
	}}}}
	var mu sync.Mutex
	var asked []string
	steps := func(_ context.Context, owner, repo string, run int64) ([]RunJob, error) {
		mu.Lock()
		asked = append(asked, fmt.Sprintf("%s/%s#%d", owner, repo, run))
		mu.Unlock()
		return []RunJob{
			{ID: 101, Name: "check", Runner: "rw-l1-b1", Steps: []JobStep{{Number: 1, Name: "Set up job", Status: "completed", Conclusion: "success"}, {Number: 2, Name: "Build", Status: "in_progress"}}},
			{ID: 102, Name: "check", Runner: "", Steps: nil},
		}, nil
	}
	fc, _, _ := setupWith(t, config.CloudSafe, h, steps)
	fc.mu.Lock()
	fc.ask = true
	fc.mu.Unlock()
	select {
	case rep := <-fc.reports:
		var st struct {
			JobSteps map[string][]JobStep `json:"job_steps"`
		}
		if err := json.Unmarshal(rep.Status, &st); err != nil {
			t.Fatal(err)
		}
		if len(st.JobSteps) != 1 || len(st.JobSteps["1f916a44-aaaa"]) != 2 || st.JobSteps["1f916a44-aaaa"][1].Status != "in_progress" {
			t.Fatalf("job_steps: %s", rep.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("report now did not report")
	}
	mu.Lock()
	if len(asked) != 1 || asked[0] != "orimovo/flowide#7" {
		t.Fatalf("asked GitHub for %v; one call covers the run", asked)
	}
	mu.Unlock()
	fc.mu.Lock()
	defer fc.mu.Unlock()
	i := slices.Index(fc.polls, "wait=25&report=1")
	if i < 0 || len(fc.polls) < 2 || strings.Contains(fc.polls[len(fc.polls)-1], "report=1") {
		t.Fatalf("polls %v: the poll after a report-now leaves report=1 out", fc.polls)
	}
}

func TestStepMatching(t *testing.T) {
	jobs := []RunJob{{ID: 1, Name: "test", Runner: "r1"}, {ID: 2, Name: "test", Runner: "r2"}, {ID: 3, Name: "lint"}}
	for _, c := range []struct {
		j    runningJob
		want int64
	}{
		{runningJob{Runner: "r2", Name: "test"}, 2},
		{runningJob{Name: "lint", JobID: "uuid"}, 3},
		{runningJob{Name: "test", JobID: "uuid"}, 0}, // a matrix: the name alone is not enough
		{runningJob{Name: "other", JobID: "1"}, 1},   // GitHub's own id
	} {
		got := match(c.j, jobs)
		if (got == nil && c.want != 0) || (got != nil && got.ID != c.want) {
			t.Fatalf("match(%+v) = %+v, want %d", c.j, got, c.want)
		}
	}
	if o, r := (runningJob{Owner: "x", Repo: "orimovo/flowide"}).ownerRepo(); o != "orimovo" || r != "flowide" {
		t.Fatalf("owner/repo from a full name: %s %s", o, r)
	}
}

func TestStepCacheKeepsStepsBrieflyAndForgetsFinishedRuns(t *testing.T) {
	calls := 0
	fetch := func(context.Context, string, string, int64) ([]RunJob, error) {
		calls++
		return []RunJob{{ID: 9, Name: "build", Runner: "r", Steps: []JobStep{{Number: 1, Name: "Build", Status: "in_progress"}}}}, nil
	}
	var c stepCache
	now := time.Unix(1000, 0)
	jobs := []runningJob{{JobID: "u1", Owner: "o", Repo: "r", Name: "build", Runner: "r", RunID: 5, State: "running"}}
	if got := c.steps(context.Background(), fetch, jobs, now); len(got["u1"]) != 1 {
		t.Fatalf("steps: %+v", got)
	}
	c.steps(context.Background(), fetch, jobs, now.Add(time.Second))
	if calls != 1 {
		t.Fatalf("fetched %d times within the TTL", calls)
	}
	c.steps(context.Background(), fetch, jobs, now.Add(stepsTTL))
	if calls != 2 {
		t.Fatalf("not fetched again after the TTL: %d", calls)
	}
	c.steps(context.Background(), fetch, nil, now)
	if len(c.runs) != 0 {
		t.Fatal("a finished run's jobs were kept")
	}
	if got := withSteps(json.RawMessage(`{"a":1}`), nil); string(got) != `{"a":1}` {
		t.Fatalf("no steps changed the status: %s", got)
	}
}

func jobLogHost() *fakeHost {
	return &fakeHost{plan: plan, status: map[string]any{"scheduler": map[string]any{"lanes": []any{
		map[string]any{"name": "orimovo/linux/l1", "jobs": []any{
			map[string]any{"job_id": "1f916a44-aaaa", "runner": "rw-l1-b1", "run_id": 7, "state": "running"},
		}},
	}}}}
}

// nextLog waits for a report that carries a job log.
func (fc *fakeCloud) nextLog(t *testing.T) (*JobLog, time.Time) {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case rep := <-fc.reports:
			if rep.JobLog != nil {
				return rep.JobLog, time.Now()
			}
		case <-deadline:
			t.Fatal("no report with a job log")
			return nil, time.Time{}
		}
	}
}

func TestJobLogIsSentOnlyForTheAskedJobWhileOn(t *testing.T) {
	var mu sync.Mutex
	var read []string
	fc, _, _ := setupWith(t, config.CloudSafe, jobLogHost(), nil, func(a *Agent) {
		a.JobLogs = func() bool { return true }
		a.Console = func(_ context.Context, runner string) ([]console.Section, error) {
			mu.Lock()
			read = append(read, runner)
			mu.Unlock()
			return []console.Section{{ID: "rec-1", Lines: []string{"##[group]Run make", "ok"}}}, nil
		}
	})
	fc.mu.Lock()
	fc.logJob = "1f916a44-aaaa"
	fc.mu.Unlock()
	fc.send(Command{ID: "c1", Action: ActDrain, Args: `{"on":false}`}) // any command reports at once
	got, first := fc.nextLog(t)
	if got.JobID != "1f916a44-aaaa" || got.Off || got.Error != "" || len(got.Sections) != 1 || got.Sections[0].Lines[1] != "ok" {
		t.Fatalf("job log: %+v", got)
	}
	_, second := fc.nextLog(t)
	if gap := second.Sub(first); gap > 6*time.Second {
		t.Fatalf("reports %v apart while the job is open; want about %v", gap, logInterval)
	}
	fc.mu.Lock()
	fc.logJob = "nope"
	fc.mu.Unlock()
	for {
		got, _ = fc.nextLog(t)
		if got.JobID == "nope" {
			break
		}
	}
	if got.Error != errJobGone || len(got.Sections) != 0 {
		t.Fatalf("a job not on this host: %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, r := range read {
		if r != "rw-l1-b1" {
			t.Fatalf("read the console of %q", r)
		}
	}
}

func TestJobLogOffSaysSoAndSendsNothing(t *testing.T) {
	var called atomic.Bool
	fc, _, _ := setupWith(t, config.CloudSafe, jobLogHost(), nil, func(a *Agent) {
		a.JobLogs = func() bool { return false }
		a.Console = func(context.Context, string) ([]console.Section, error) {
			called.Store(true)
			return []console.Section{{ID: "x", Lines: []string{"secret-ish"}}}, nil
		}
	})
	fc.mu.Lock()
	fc.logJob = "1f916a44-aaaa"
	fc.mu.Unlock()
	fc.send(Command{ID: "c1", Action: ActDrain, Args: `{"on":false}`})
	got, _ := fc.nextLog(t)
	if !got.Off || len(got.Sections) != 0 {
		t.Fatalf("job_logs off sent %+v", got)
	}
	if called.Load() {
		t.Fatal("read the console with job_logs off")
	}
}

func TestCleanupReportsAFreshPlanAfterwards(t *testing.T) {
	after := []core.CleanupHost{{Host: "home-ci", Items: []core.CleanupItem{
		{ID: "images", Label: "unused Docker images", Bytes: 0, Class: core.CleanAuto},
	}}}
	fc, _, _ := setupWith(t, config.CloudSafe, &fakeHost{plan: plan, after: after}, nil)
	fc.send(Command{ID: "a1", Action: ActCleanup, Args: `{"items":["home-ci/images"]}`})
	if r := fc.result(t); !r.OK {
		t.Fatalf("cleanup: %+v", r)
	}
	// Reports are 10 s apart: the plan made after the cleanup comes at once.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case rep := <-fc.reports:
			if len(rep.Cleanup) == 1 && len(rep.Cleanup[0].Items) == 1 && rep.Cleanup[0].Items[0].Bytes == 0 {
				return
			}
		case <-deadline:
			t.Fatal("no fresh plan reported after the cleanup")
		}
	}
}

// Linking again sends the old link, so the service keeps the host's record.
func TestLinkAgainSendsThePreviousLink(t *testing.T) {
	fc, a, _ := setup(t, config.CloudSafe)
	first, err := Load("t")
	if err != nil || first == nil {
		t.Fatal(err)
	}
	if _, err := a.Link(context.Background(), first.Server, "abcd-2345", "home-ci"); err != nil {
		t.Fatal(err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	got := fc.enrols[len(fc.enrols)-1]
	if got.Previous == nil || got.Previous.HostID != first.HostID || got.Previous.Token != first.Token {
		t.Fatalf("re-link sent %+v", got.Previous)
	}
	if fc.enrols[len(fc.enrols)-2].Previous != nil {
		t.Fatal("the first link sent a previous link")
	}
}
