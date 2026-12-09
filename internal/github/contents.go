package gh

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/go-github/v93/github"
)

// CommitSHA resolves ref (a branch, tag or commit) to a commit SHA.
func (r *REST) CommitSHA(ctx context.Context, owner, repo, ref string) (string, error) {
	sha, resp, err := r.c.Repositories.GetCommitSHA1(ctx, owner, repo, ref, "")
	if err != nil {
		return "", wrap("resolve "+ref, resp, err)
	}
	return strings.TrimSpace(sha), nil
}

// ListMyRepos lists the repos the token's user can read, most recently
// pushed first, as owner/name.
func (r *REST) ListMyRepos(ctx context.Context) ([]Repo, error) {
	var out []Repo
	opts := &github.RepositoryListByAuthenticatedUserOptions{Sort: "pushed", ListOptions: github.ListOptions{PerPage: 100}}
	for page := 0; page < 10; page++ { // 1000 repos is plenty to pick from
		rs, resp, err := r.c.Repositories.ListByAuthenticatedUser(ctx, opts)
		if err != nil {
			return nil, wrap("list repos", resp, err)
		}
		for _, x := range rs {
			out = append(out, Repo{Owner: x.GetOwner().GetLogin(), Name: x.GetName(), DefaultBranch: x.GetDefaultBranch(), Private: x.GetPrivate(), Archived: x.GetArchived(), Fork: x.GetFork()})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

// FindFiles lists the paths in repo at ref whose name ends in suffix,
// sorted.
func (r *REST) FindFiles(ctx context.Context, owner, repo, ref, suffix string) ([]string, error) {
	t, resp, err := r.c.Git.GetTree(ctx, owner, repo, ref, true)
	if err != nil {
		return nil, wrap("list files", resp, err)
	}
	var out []string
	for _, e := range t.Entries {
		if e.GetType() == "blob" && strings.HasSuffix(e.GetPath(), suffix) {
			out = append(out, e.GetPath())
		}
	}
	sort.Strings(out)
	if t.GetTruncated() {
		return out, fmt.Errorf("list files: %s/%s is too large to list whole; type the path instead", owner, repo)
	}
	return out, nil
}
