package cloudlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// Timings.
const (
	defaultInterval = 60 * time.Second
	minInterval     = 10 * time.Second
	maxInterval     = 5 * time.Minute
	planEvery       = 15 * time.Minute
	pollWait        = 25 * time.Second // the server holds a poll this long
	maxBackoff      = 2 * time.Minute
	commandTimeout  = 30 * time.Minute
)

// errRevoked is the service refusing the host's token.
var errRevoked = errors.New("runner-warden Cloud no longer accepts this host's link")

// Agent keeps an instance's Cloud link connected. It is created always and
// idles until the instance is linked.
type Agent struct {
	ConfigTools   func() (string, *ConfigEditor)
	Propose       func(context.Context, configsync.Proposal) (gh.PR, error)
	UpdateStatus  func(context.Context) string
	SetAutoUpdate func(context.Context, bool) error
	Instance      string
	Version       string
	Host          Host
	// Capability returns the host's cap, cloud.actions.
	Capability func() string
	Log        *slog.Logger
	HTTP       *http.Client
	// Steps fetches a running job's steps from GitHub; nil sends none. It
	// runs only while someone has the host open.
	Steps StepsFunc
	// JobLogs says whether the host may send a job's console output
	// (cloud.job_logs); Console reads it. Output is sent only for the job
	// the service asks for, which it does while someone has that job open.
	JobLogs func() bool
	Console ConsoleFunc
	// Terminal opts into terminal.run, subject to the host action cap.
	Terminal        bool
	terminalCommand commandFactory
	now             func() time.Time
	steps           stepCache

	wake chan struct{} // link changed
	kc   chan struct{} // report now

	mu       sync.Mutex
	cancel   context.CancelFunc // the running session
	state    Info               // connection fields only
	plan     []core.CleanupHost
	planAt   time.Time
	planSent time.Time
	seen     map[string]time.Time // command ids run, until they expire
	logJob   string               // the job whose output the service asked for
}

func (a *Agent) init() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wake == nil {
		a.wake = make(chan struct{}, 1)
		a.kc = make(chan struct{}, 1)
		a.seen = map[string]time.Time{}
	}
	if a.now == nil {
		a.now = time.Now
	}
	if a.HTTP == nil {
		a.HTTP = &http.Client{Timeout: pollWait + 20*time.Second}
	}
	if a.Log == nil {
		a.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// New builds an agent.
func New(instance, version string, host Host, capability func() string, log *slog.Logger) *Agent {
	a := &Agent{Instance: instance, Version: version, Host: host, Capability: capability, Log: log}
	a.init()
	return a
}

func (a *Agent) host() Host { return a.Host }

func (a *Agent) capability() string {
	if a.Capability == nil {
		return ""
	}
	return a.Capability()
}

// Info is the stored link and how its connection is doing.
func (a *Agent) Info() Info {
	a.init()
	l, err := Load(a.Instance)
	if err != nil {
		return Info{LastError: err.Error()}
	}
	if l == nil {
		return Info{}
	}
	in := l.Info()
	a.mu.Lock()
	in.Connected, in.LastReport, in.LastError, in.Watching = a.state.Connected, a.state.LastReport, a.state.LastError, a.state.Watching
	a.mu.Unlock()
	in.Actions = a.capability()
	return in
}

func (a *Agent) signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (a *Agent) kick() { a.signal(a.kc) }

// restart ends the running session so Loop picks up a changed link.
func (a *Agent) restart() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	a.signal(a.wake)
}

func (a *Agent) setState(f func(*Info)) {
	a.mu.Lock()
	f(&a.state)
	a.mu.Unlock()
}

func (a *Agent) setPlan(p []core.CleanupHost) {
	a.mu.Lock()
	a.plan, a.planAt = p, a.now()
	a.mu.Unlock()
}

// Loop runs until ctx ends: idle without a link, connected with one,
// backing off while Cloud can't be reached. Jobs never wait on it.
func (a *Agent) Loop(ctx context.Context) error {
	a.init()
	backoff := 5 * time.Second
	for {
		l, err := Load(a.Instance)
		if err != nil {
			a.Log.Warn("cloud link unreadable", "error", err.Error())
		}
		if err != nil || l == nil || l.Revoked != "" {
			a.setState(func(s *Info) { *s = Info{} })
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-a.wake:
				continue
			}
		}
		start := a.now()
		err = a.session(ctx, l)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errRevoked) {
			a.Log.Warn("cloud link revoked: run `runner-warden cloud link` to link again", "server", l.Server)
			l.Revoked = a.now().UTC().Format(time.RFC3339)
			if err := Save(a.Instance, *l); err != nil {
				a.Log.Warn("cloud link: could not mark revoked", "error", err.Error())
			}
			continue
		}
		if err != nil {
			a.setState(func(s *Info) { s.Connected, s.LastError = false, err.Error() })
			a.Log.Info("cloud unreachable; retrying", "error", err.Error(), "in", backoff.String())
		}
		if a.now().Sub(start) > time.Minute {
			backoff = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.wake:
			backoff = 5 * time.Second
		case <-time.After(backoff):
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

// session reports and polls until either fails or the link changes.
func (a *Agent) session(parent context.Context, l *Link) error {
	ctx, cancel := context.WithCancel(parent)
	a.mu.Lock()
	a.cancel = cancel
	a.mu.Unlock()
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- a.reportLoop(ctx, l) }()
	go func() { errc <- a.pollLoop(ctx, l) }()
	err := <-errc
	cancel()
	if other := <-errc; err == nil {
		err = other // the loop stopped by cancel
	}
	if parent.Err() == nil && errors.Is(err, context.Canceled) {
		return nil // the link changed
	}
	return err
}

func (a *Agent) reportLoop(ctx context.Context, l *Link) error {
	for {
		interval, err := a.report(ctx, l)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.kc:
		case <-time.After(interval):
		}
	}
}

// report sends one report and returns how long to wait for the next.
func (a *Agent) report(ctx context.Context, l *Link) (time.Duration, error) {
	st, err := a.host().Status(ctx)
	if err != nil {
		return 0, fmt.Errorf("status: %w", err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return 0, err
	}
	a.mu.Lock()
	watched := a.state.Watching
	a.mu.Unlock()
	if watched && a.Steps != nil {
		raw = withSteps(raw, a.steps.steps(ctx, a.Steps, jobsWithSteps(raw), a.now()))
	}
	rep := Report{SentAt: a.now().UTC(), Version: a.Version, Actions: a.capability(), Status: raw}
	rep.Terminal = a.terminalEnabled(rep.Actions)
	if a.ConfigTools != nil && allowed(rep.Actions, TierReview) {
		rep.GitHubLogin, rep.ConfigEditor = a.ConfigTools()
	}
	if a.UpdateStatus != nil {
		rep.AutoUpdate = a.UpdateStatus(ctx)
	}
	a.mu.Lock()
	stale := a.now().Sub(a.planAt) > planEvery
	job := a.logJob
	a.mu.Unlock()
	if job != "" {
		rep.JobLog = a.jobLog(ctx, raw, job)
	}
	if stale {
		if plan, err := a.host().CleanupPlan(ctx); err == nil {
			a.setPlan(plan)
		} else {
			a.Log.Debug("cloud: cleanup plan failed", "error", err.Error())
		}
	}
	a.mu.Lock()
	if a.planAt.After(a.planSent) {
		rep.Cleanup, rep.CleanupAt = a.plan, a.planAt.UTC()
	}
	planAt := a.planAt
	a.mu.Unlock()
	var resp ReportResponse
	if err := a.call(ctx, l, http.MethodPost, PathReport, rep, &resp); err != nil {
		return 0, err
	}
	a.mu.Lock()
	a.planSent = planAt
	a.logJob = resp.LogJob
	a.mu.Unlock()
	a.setState(func(s *Info) {
		s.Connected, s.LastReport, s.LastError, s.Watching = true, a.now(), "", resp.Watching
	})
	if resp.LogJob != "" && a.jobLogsOn() {
		return logInterval, nil // someone is reading the job's output
	}
	if resp.LogJob != "" && job != resp.LogJob {
		return 0, nil // say "off" for the newly asked job now
	}
	iv := time.Duration(resp.IntervalSeconds) * time.Second
	if iv == 0 {
		iv = defaultInterval
	}
	return min(max(iv, minInterval), maxInterval), nil
}

func (a *Agent) pollLoop(ctx context.Context, l *Link) error {
	asked := false
	for {
		var resp CommandsResponse
		q := "?wait=" + strconv.Itoa(int(pollWait.Seconds()))
		if !asked {
			q += "&report=1" // we act on "report now"
		}
		// Right after a "report now" the next poll leaves it out, so the
		// service holds it while that report is on its way.
		asked = false
		if err := a.call(ctx, l, http.MethodGet, PathCommands+q, nil, &resp); err != nil {
			return err
		}
		if resp.Report {
			asked = true
			// Someone opened a page: report now, steps and all.
			a.setState(func(s *Info) { s.Watching = true })
			a.kick()
		}
		for _, c := range resp.Commands {
			progress := func(p Progress) error {
				return a.call(ctx, l, http.MethodPost, PathProgress, p, nil)
			}
			res := a.handle(ctx, l.Key, l.HostID, c, progress)
			if res == nil {
				continue // already ran
			}
			if err := a.call(ctx, l, http.MethodPost, PathResults, res, nil); err != nil {
				return err
			}
			if c.Action == ActCleanup && !res.Refused {
				// After the result, so the dashboard hears it is done first.
				a.replan(ctx)
			}
		}
	}
}

// handle verifies and runs one command; nil for a repeat.
func (a *Agent) handle(ctx context.Context, key, hostID string, c Command, progress func(Progress) error) *Result {
	now := a.now()
	a.mu.Lock()
	for id, exp := range a.seen {
		if now.After(exp) {
			delete(a.seen, id)
		}
	}
	_, dup := a.seen[c.ID]
	a.mu.Unlock()
	if dup {
		return nil
	}
	if err := c.verify(key, hostID, now); err != nil {
		a.Log.Warn("cloud command refused", "id", c.ID, "action", c.Action, "error", err.Error())
		return &Result{CommandID: c.ID, Refused: true, Error: err.Error()}
	}
	a.mu.Lock()
	a.seen[c.ID] = time.Unix(c.ExpiresAt, 0).Add(clockSkew)
	a.mu.Unlock()
	a.Log.Info("cloud command", "id", c.ID, "action", c.Action, "by", c.Actor)
	cctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	out, err := a.run(cctx, c, progress)
	switch {
	case errors.Is(err, errRefused):
		a.Log.Warn("cloud command refused", "id", c.ID, "action", c.Action, "error", err.Error())
		return &Result{CommandID: c.ID, Refused: true, Error: strings.TrimPrefix(err.Error(), errRefused.Error()+": ")}
	case err != nil:
		a.Log.Warn("cloud command failed", "id", c.ID, "action", c.Action, "error", err.Error())
		return &Result{CommandID: c.ID, Error: err.Error(), Output: out}
	}
	a.kick() // the dashboard sees the effect at once
	return &Result{CommandID: c.ID, OK: true, Output: out}
}

// call makes one signed request to the service.
func (a *Agent) call(ctx context.Context, l *Link, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = b
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(l.Server, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ts := a.now().Unix()
	sigPath := path
	if u, err := url.Parse(path); err == nil {
		sigPath = u.Path
	}
	req.Header.Set("Authorization", "Bearer "+l.Token)
	req.Header.Set(HeaderHost, l.HostID)
	req.Header.Set(HeaderTime, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, Sign(l.Key, RequestSigningBytes(method, sigPath, ts, body)))
	req.Header.Set("User-Agent", "runner-warden/"+a.Version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return errRevoked
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

// Link enrols this instance with a one-time code from the dashboard and
// starts the connection. An existing link is replaced.
func (a *Agent) Link(ctx context.Context, server, code, name string) (Info, error) {
	a.init()
	code = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	if len(code) != 8 {
		return Info{}, errors.New("the code from the dashboard has 8 characters")
	}
	server = strings.TrimRight(Server(server), "/")
	if u, err := url.Parse(server); err != nil || u.Host == "" || (u.Scheme != "https" && !localhost(u.Hostname())) {
		return Info{}, fmt.Errorf("server %q: want an https:// address", server)
	}
	hostname, _ := os.Hostname()
	if name == "" {
		name = a.Instance
	}
	er0 := EnrolRequest{Code: code, Name: name, Hostname: hostname, Version: a.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if old, err := Load(a.Instance); err == nil && old != nil && strings.TrimRight(old.Server, "/") == server && old.HostID != "" && old.Token != "" {
		er0.Previous = &PreviousLink{HostID: old.HostID, Token: old.Token}
	}
	body, _ := json.Marshal(er0)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+PathEnrol, bytes.NewReader(body))
	if err != nil {
		return Info{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "runner-warden/"+a.Version)
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return Info{}, fmt.Errorf("could not reach %s: %w", server, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusNotFound, http.StatusGone, http.StatusUnauthorized, http.StatusForbidden:
		return Info{}, errors.New("runner-warden Cloud did not accept that code: it may have expired (codes last 15 minutes) or been used; make a new one in the dashboard")
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Info{}, fmt.Errorf("enrol: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var er EnrolResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&er); err != nil {
		return Info{}, fmt.Errorf("enrol: %w", err)
	}
	if !validKey(er.Key) || er.HostID == "" || er.Token == "" {
		return Info{}, errors.New("enrol: the service sent no usable host key")
	}
	l := Link{Server: server, HostID: er.HostID, HostName: name, Workspace: er.Workspace, WorkspaceName: er.WorkspaceName,
		Token: er.Token, Key: er.Key, LinkedAt: a.now().UTC()}
	if err := Save(a.Instance, l); err != nil {
		return Info{}, err
	}
	a.Log.Info("cloud linked", "server", server, "workspace", l.WorkspaceName, "host_id", l.HostID)
	a.restart()
	return l.Info(), nil
}

// Unlink tells the service (best effort) and removes the link.
func (a *Agent) Unlink(ctx context.Context) error {
	a.init()
	l, err := Load(a.Instance)
	if err == nil && l != nil && l.Revoked == "" {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := a.call(cctx, l, http.MethodPost, PathUnlink, struct{}{}, nil); err != nil && !errors.Is(err, errRevoked) {
			a.Log.Warn("cloud unlink: the service was not told; remove the host in the dashboard too", "error", err.Error())
		}
		cancel()
	}
	if err := Remove(a.Instance); err != nil {
		return err
	}
	a.Log.Info("cloud unlinked")
	a.restart()
	return nil
}

func localhost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }
