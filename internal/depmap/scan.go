package depmap

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/orimovo/runner-warden/internal/core"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/repoconf"
)

// GitHub is the read-only API Scan needs.
type GitHub interface {
	ListOrgRepos(ctx context.Context, org string) ([]gh.Repo, error)
	DefaultBranch(ctx context.Context, owner, repo string) (string, error)
	ListWorkflowFiles(ctx context.Context, owner, repo, ref string) ([]gh.WorkflowFile, error)
	GetFile(ctx context.Context, owner, repo, path, ref string) ([]byte, string, error)
}

// ScanInput configures Scan.
type ScanInput struct {
	Targets []core.Target
	Prefix  string
	GH      GitHub
	// Only limits the scan to these owner/name repos (any case); empty = all.
	Only []string
	// Concurrency bounds parallel repo scans (default 4).
	Concurrency int
	// Progress, when set, is called with (done, total) after each repo, one
	// call at a time.
	Progress func(done, total int)
}

// RepoError is a repo or file that could not be read.
type RepoError struct {
	Repo  string `json:"repo"`
	Error string `json:"error"`
}

// Result is a scan's uses and the repos it could not read.
type Result struct {
	Repos  []string    `json:"repos"`
	Uses   []Use       `json:"uses"`
	Errors []RepoError `json:"errors,omitempty"`
}

// Scan reads every workflow, and .github/runner-warden.yml, on the default
// branch of each repo the targets cover. It changes nothing.
func Scan(ctx context.Context, in ScanInput) (*Result, error) {
	only := map[string]bool{}
	for _, r := range in.Only {
		only[strings.ToLower(r)] = true
	}
	repos := map[string]gh.Repo{}
	for _, t := range in.Targets {
		if t.IsOrg() {
			list, err := in.GH.ListOrgRepos(ctx, t.Owner)
			if err != nil {
				return nil, fmt.Errorf("list repos of %s: %w", t.Owner, err)
			}
			for _, r := range list {
				if !r.Archived {
					repos[r.Owner+"/"+r.Name] = r
				}
			}
			continue
		}
		db, err := in.GH.DefaultBranch(ctx, t.Owner, t.Repo)
		if err != nil {
			return nil, fmt.Errorf("default branch of %s: %w", t, err)
		}
		repos[t.String()] = gh.Repo{Owner: t.Owner, Name: t.Repo, DefaultBranch: db}
	}
	keys := make([]string, 0, len(repos))
	for k := range repos {
		if len(only) == 0 || only[strings.ToLower(k)] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	type one struct {
		uses []Use
		errs []RepoError
	}
	res := make([]one, len(keys))
	conc := in.Concurrency
	if conc <= 0 {
		conc = 4
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for i, k := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			res[i].uses, res[i].errs = scanRepo(ctx, in, repos[k])
			if in.Progress != nil {
				mu.Lock()
				done++
				in.Progress(done, len(keys))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := &Result{Repos: keys}
	for _, r := range res {
		out.Uses = append(out.Uses, r.uses...)
		out.Errors = append(out.Errors, r.errs...)
	}
	return out, nil
}

func scanRepo(ctx context.Context, in ScanInput, r gh.Repo) ([]Use, []RepoError) {
	name := r.Owner + "/" + r.Name
	var uses []Use
	var errs []RepoError
	files, err := in.GH.ListWorkflowFiles(ctx, r.Owner, r.Name, r.DefaultBranch)
	if err != nil {
		return nil, []RepoError{{Repo: name, Error: err.Error()}}
	}
	for _, f := range files {
		src, _, err := in.GH.GetFile(ctx, r.Owner, r.Name, f.Path, r.DefaultBranch)
		if err != nil {
			errs = append(errs, RepoError{Repo: name, Error: f.Path + ": " + err.Error()})
			continue
		}
		us, err := Analyze(src, name, f.Path, in.Prefix)
		if err != nil {
			errs = append(errs, RepoError{Repo: name, Error: err.Error()})
			continue
		}
		uses = append(uses, us...)
	}
	// The repo's own runner image choices run on this instance's Linux runners.
	if src, _, err := in.GH.GetFile(ctx, r.Owner, r.Name, repoconf.Path, r.DefaultBranch); err == nil {
		if f, err := repoconf.Parse(src); err == nil {
			if f.Image != "" {
				uses = append(uses, Use{Kind: Image, Name: f.Image, Repo: name, File: repoconf.Path, Job: "*", Runner: RunnerLinux, Via: "runner image"})
			}
			for _, j := range f.Jobs {
				if j.Image != "" {
					uses = append(uses, Use{Kind: Image, Name: j.Image, Repo: name, File: repoconf.Path, Job: j.Match, Runner: RunnerLinux, Via: "runner image"})
				}
			}
		}
	}
	return uses, errs
}
