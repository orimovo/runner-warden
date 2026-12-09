package configsync

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

// LinkRequest links the instance to a config file in GitHub, or (Off)
// unlinks it. A dry run reads and validates the file and shows how it
// differs from the live config, and changes nothing.
type LinkRequest struct {
	Repo      string `json:"repo,omitempty"`
	Path      string `json:"path,omitempty"`
	Ref       string `json:"ref,omitempty"`      // "" = the repo's default branch
	Interval  string `json:"interval,omitempty"` // "" = 5m
	TokenFile string `json:"token_file,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`
	Off       bool   `json:"off,omitempty"`
}

// LinkResponse is what a link found and did.
type LinkResponse struct {
	Source Source `json:"source"`
	Commit string `json:"commit,omitempty"`
	// Diff is the change to the live config, as -/+ lines; "" when the
	// file is the same.
	Diff   string `json:"diff,omitempty"`
	Status Status `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Link checks the file the request names with this host's token and, unless
// it is a dry run, saves the link and applies the file at once.
func (s *Syncer) Link(ctx context.Context, req LinkRequest) LinkResponse {
	s.check.Lock()
	defer s.check.Unlock()
	if req.Off {
		if req.DryRun {
			return LinkResponse{Status: s.Status()}
		}
		if err := RemoveSource(s.o.Instance); err != nil {
			return LinkResponse{Error: err.Error(), Status: s.Status()}
		}
		s.o.Log.Info("config sync: unlinked; config.toml is managed on this host again")
		s.setStatus(Status{Result: ResultOff})
		return LinkResponse{Status: s.Status()}
	}
	src := Source{Repo: req.Repo, Path: req.Path, Ref: req.Ref, TokenFile: req.TokenFile}
	if req.Interval != "" {
		d, err := time.ParseDuration(req.Interval)
		if err != nil {
			return LinkResponse{Error: fmt.Sprintf("interval: %v", err)}
		}
		src.Interval = config.Duration(d)
	}
	fail := func(err error) LinkResponse { return LinkResponse{Source: src, Error: err.Error(), Status: s.Status()} }
	if src.Ref == "" {
		src.Ref = "main" // placeholder for the shape check below
	}
	if err := src.Validate(); err != nil {
		return fail(err)
	}
	c, err := s.client(src)
	if err != nil {
		return fail(err)
	}
	if req.Ref == "" {
		b, err := c.DefaultBranch(ctx, src.Owner(), src.Name())
		if err != nil {
			return fail(notFoundHint(err, src))
		}
		src.Ref = b
	}
	sha, data, err := s.fetch(ctx, src, "")
	if err != nil {
		return fail(err)
	}
	if _, err := Validate(data, s.o.Current, s.o.Instance); err != nil {
		return LinkResponse{Source: src, Commit: sha, Error: err.Error(), Status: s.Status()}
	}
	live, _ := os.ReadFile(configPath(s.o.Instance))
	resp := LinkResponse{Source: src, Commit: sha, Diff: Diff(string(live), string(data))}
	if req.DryRun {
		resp.Status = s.Status()
		return resp
	}
	if err := SaveSource(s.o.Instance, src); err != nil {
		return fail(err)
	}
	s.o.Log.Info("config sync: linked", "source", src.String(), "commit", Short(sha))
	s.setStatus(Status{}) // a new link starts a new history
	resp.Status = s.checkLocked(ctx)
	return resp
}
