package configsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// GitHub is the part of the REST client the syncer uses.
type GitHub interface {
	CommitSHA(ctx context.Context, owner, repo, ref string) (string, error)
	GetFile(ctx context.Context, owner, repo, path, ref string) ([]byte, string, error)
	DefaultBranch(ctx context.Context, owner, repo string) (string, error)
}

// Options are the syncer's inputs.
type Options struct {
	Instance string
	// Current is the config the service is running with.
	Current *config.Config
	Log     *slog.Logger
	// NewGitHub builds a client for a token; default the REST client.
	NewGitHub func(token string) (GitHub, error)
	// LinkToken is the GitHub link's token ("" for none); default
	// ghlink.Token. It is used when the source names no token_file.
	LinkToken func() string
	// Restart drains the service and starts it again in place with the
	// config now on disk. Running jobs keep going and are adopted.
	Restart func(reason string)
}

// Syncer checks the linked file and applies new versions.
type Syncer struct {
	o     Options
	check sync.Mutex // one check or link at a time
	mu    sync.Mutex
	st    Status
	wake  chan struct{}
}

// New loads the saved status. It never fails: a broken status file only
// loses history.
func New(o Options) *Syncer {
	if o.NewGitHub == nil {
		o.NewGitHub = func(token string) (GitHub, error) { return gh.NewREST(token) }
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.LinkToken == nil {
		inst := o.Instance
		o.LinkToken = func() string { return ghlink.Token(inst) }
	}
	st, err := LoadStatus(o.Instance)
	if err != nil {
		o.Log.Warn("config sync status unreadable; starting fresh", "error", err.Error())
	}
	s := &Syncer{o: o, st: st, wake: make(chan struct{}, 1)}
	if src, err := LoadSource(o.Instance); err == nil && src == nil {
		s.st = Status{Result: ResultOff}
	}
	return s
}

// Started marks the version the service started with as good, on disk and
// in this syncer. The syncer read its status before the start was proven:
// keeping that copy would leave it "restarting" for good, and its next
// check would write the pending commit back and skip GitHub.
func (s *Syncer) Started() {
	Started(s.o.Instance, s.o.Log)
	st, err := LoadStatus(s.o.Instance)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.st.Result != ResultOff {
		s.st = st
	}
	s.mu.Unlock()
}

// Status is the last check's outcome.
func (s *Syncer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *Syncer) setStatus(st Status) {
	s.mu.Lock()
	s.st = st
	s.mu.Unlock()
	if err := SaveStatus(s.o.Instance, st); err != nil {
		s.o.Log.Warn("config sync status not saved", "error", err.Error())
	}
}

// Loop checks the source every interval until ctx ends. With no link it
// looks for one every minute, so linking needs no restart.
func (s *Syncer) Loop(ctx context.Context) error {
	t := time.NewTimer(15 * time.Second) // let the service settle first
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		case <-s.wake:
		}
		s.Check(ctx)
		next := time.Minute
		if src, err := LoadSource(s.o.Instance); err == nil && src != nil {
			next = src.Every()
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(next)
	}
}

// Wake asks the loop for a check now.
func (s *Syncer) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Check runs one pass now and returns what it found.
func (s *Syncer) Check(ctx context.Context) Status {
	s.check.Lock()
	defer s.check.Unlock()
	return s.checkLocked(ctx)
}

// SyncRequest is a check asked for by a person.
type SyncRequest struct {
	// Retry tries a commit refused before again (it may have failed for a
	// reason that has passed, such as Docker not being up yet).
	Retry bool `json:"retry,omitempty"`
}

// CheckNow is Check for a person: with Retry, a refused commit is tried
// again.
func (s *Syncer) CheckNow(ctx context.Context, req SyncRequest) Status {
	s.check.Lock()
	defer s.check.Unlock()
	if req.Retry {
		st := s.Status()
		if st.Rejected != "" {
			s.o.Log.Info("config sync: retrying a refused commit", "commit", Short(st.Rejected))
			st.Rejected = ""
			s.setStatus(st)
		}
	}
	return s.checkLocked(ctx)
}

func (s *Syncer) checkLocked(ctx context.Context) Status {
	st := s.Status()
	src, err := LoadSource(s.o.Instance)
	if err != nil {
		st.Result, st.Error, st.ErrorAt = ResultError, err.Error(), time.Now()
		s.setStatus(st)
		return st
	}
	if src == nil {
		if st.Result != ResultOff {
			s.setStatus(Status{Result: ResultOff})
		}
		return s.Status()
	}
	if st.Repo != src.Repo || st.Path != src.Path || st.Ref != src.Ref {
		st = Status{} // a new link starts a new history
	}
	st.Repo, st.Path, st.Ref, st.Interval = src.Repo, src.Path, src.Ref, src.Every().String()
	st.CheckedAt = time.Now()
	if st.Pending != "" {
		// Written but not started with yet: the restart will settle it.
		s.setStatus(st)
		return st
	}
	sha, data, err := s.fetch(ctx, *src, st.Rejected)
	if err != nil {
		if st.Result != ResultError || st.Error != err.Error() {
			s.o.Log.Warn("config sync: cannot read the config in GitHub; keeping the live config", "source", src.String(), "error", err.Error())
		}
		st.Result, st.Error, st.ErrorAt = ResultError, err.Error(), time.Now()
		s.setStatus(st)
		return st
	}
	if sha == st.Rejected {
		// Refused before: wait for a new commit. Result stays as it was.
		if st.Result == ResultError {
			st.Result = ResultRejected
		}
		s.setStatus(st)
		return st
	}
	live, err := os.ReadFile(configPath(s.o.Instance))
	if err != nil {
		st.Result, st.Error, st.ErrorAt = ResultError, "read live config: "+err.Error(), time.Now()
		s.setStatus(st)
		return st
	}
	if bytes.Equal(live, data) {
		if st.Commit != sha {
			s.o.Log.Info("config sync: live config matches GitHub", "source", src.String(), "commit", Short(sha))
		}
		st.Commit, st.Result, st.Error, st.Rejected, st.LocalEdit = sha, ResultInSync, "", "", false
		s.setStatus(st)
		return st
	}
	next, err := Validate(data, s.o.Current, s.o.Instance)
	if err != nil {
		s.o.Log.Error("config sync: new config refused; keeping the live config", "source", src.String(), "commit", Short(sha), "error", err.Error())
		st.Rejected, st.Result, st.Error, st.ErrorAt = sha, ResultRejected, err.Error(), time.Now()
		s.setStatus(st)
		return st
	}
	st.LocalEdit = st.Commit == sha // same commit, different file: someone edited it here
	return s.apply(st, sha, live, data, next)
}

// apply writes data as the live config, keeping live as the last good
// one, and restarts the service in place when the change has an effect.
func (s *Syncer) apply(st Status, sha string, live, data []byte, next *config.Config) Status {
	mode, gid := fs.FileMode(0o640), -1
	if fi, err := os.Stat(configPath(s.o.Instance)); err == nil {
		mode, gid = fi.Mode().Perm(), fileGID(fi)
	}
	if len(live) > 0 {
		if err := writeAtomic(LastGoodPath(s.o.Instance), live, mode, gid); err != nil {
			st.Result, st.Error, st.ErrorAt = ResultError, "keep last good config: "+err.Error(), time.Now()
			s.setStatus(st)
			return st
		}
	}
	if err := writeAtomic(configPath(s.o.Instance), data, mode, gid); err != nil {
		st.Result, st.Error, st.ErrorAt = ResultError, "write config: "+err.Error(), time.Now()
		s.setStatus(st)
		return st
	}
	st.Error, st.Rejected = "", ""
	if s.o.Current != nil && reflect.DeepEqual(next, s.o.Current) || s.o.Restart == nil {
		st.Commit, st.Result, st.AppliedAt = sha, ResultApplied, time.Now()
		s.o.Log.Info("config sync: applied; nothing in effect changed, no restart needed", "commit", Short(sha), "replaced_local_edit", st.LocalEdit)
		s.setStatus(st)
		return st
	}
	st.Pending, st.Attempts, st.Result = sha, 0, ResultRestarting
	s.setStatus(st)
	s.o.Log.Info("config sync: applied; restarting in place to use it (running jobs keep going)", "commit", Short(sha), "replaced_local_edit", st.LocalEdit)
	s.o.Restart("config " + Short(sha))
	return st
}

func (s *Syncer) client(src Source) (GitHub, error) {
	// A token of the person's own first, then the GitHub link, then the
	// instance's token.
	file := src.TokenFile
	if file == "" {
		if t := s.o.LinkToken(); t != "" {
			return s.o.NewGitHub(t)
		}
	}
	if file == "" && s.o.Current != nil {
		file = s.o.Current.GitHub.TokenFile
	}
	if file == "" {
		return nil, errors.New("no token: link GitHub with `runner-warden config source`")
	}
	tok, err := gh.Token(file)
	if err != nil {
		return nil, err
	}
	return s.o.NewGitHub(tok)
}

// fetch resolves the ref and reads the file at that exact commit, so the
// commit recorded is the one the bytes came from. The file is not read when
// the commit is skip (refused before).
func (s *Syncer) fetch(ctx context.Context, src Source, skip string) (string, []byte, error) {
	c, err := s.client(src)
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sha, err := c.CommitSHA(ctx, src.Owner(), src.Name(), src.Ref)
	if err != nil {
		return "", nil, notFoundHint(err, src)
	}
	if sha == skip {
		return sha, nil, nil
	}
	data, _, err := c.GetFile(ctx, src.Owner(), src.Name(), src.Path, sha)
	if err != nil {
		return "", nil, notFoundHint(err, src)
	}
	return sha, data, nil
}

func notFoundHint(err error, src Source) error {
	if errors.Is(err, gh.ErrNotFound) {
		return fmt.Errorf("%w (GitHub shows a private repo as not found to a sign-in that cannot read it: link a GitHub account that can read %s with `runner-warden config source`, or set token_file in config-source.toml)", err, src.Repo)
	}
	return err
}

// Validate parses data as a config, with every check `config validate`
// makes, and refuses changes that cannot be applied by a sync: another
// instance, prefix or state directory, or a token file this host lacks.
func Validate(data []byte, cur *config.Config, instance string) (*config.Config, error) {
	f, err := os.CreateTemp("", "runner-warden-config-*.toml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // temp file
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	next, err := config.Load(f.Name())
	if err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	if next.Instance != instance {
		return nil, fmt.Errorf("the file is for instance %q, this is %q", next.Instance, instance)
	}
	if cur != nil {
		if next.Prefix != cur.Prefix {
			return nil, fmt.Errorf("prefix changes from %q to %q: change it with `runner-warden prefix set`, then update the file", cur.Prefix, next.Prefix)
		}
		if next.StateDir != cur.StateDir {
			return nil, fmt.Errorf("state_dir changes from %s to %s: move it by hand", cur.StateDir, next.StateDir)
		}
	}
	if _, err := gh.Token(next.GitHub.TokenFile); err != nil {
		return nil, fmt.Errorf("github.token_file: %w", err)
	}
	return next, nil
}
