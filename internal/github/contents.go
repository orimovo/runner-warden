package gh

import (
	"context"
	"errors"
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

// Login is the token's user and its OAuth scopes (ScopesUnknown for tokens
// that report none).
func (r *REST) Login(ctx context.Context) (string, []string, error) {
	u, resp, err := r.c.Users.Get(ctx, "")
	if err != nil {
		return "", nil, wrap("who am I", resp, err)
	}
	hv, ok := resp.Header["X-Oauth-Scopes"]
	if !ok {
		return u.GetLogin(), []string{ScopesUnknown}, nil
	}
	var scopes []string
	for _, part := range strings.Split(strings.Join(hv, ","), ",") {
		if s := strings.TrimSpace(part); s != "" {
			scopes = append(scopes, s)
		}
	}
	return u.GetLogin(), scopes, nil
}

// Package is a container image in GitHub's registry.
type Package struct {
	Owner string
	Name  string
	Org   bool // owned by an org, not the user
}

// Image is the package's ghcr.io reference without a tag.
func (p Package) Image() string { return "ghcr.io/" + strings.ToLower(p.Owner) + "/" + p.Name }

// ListContainerImages lists the container packages the token's user and
// orgs own (needs read:packages).
func (r *REST) ListContainerImages(ctx context.Context) ([]Package, error) {
	login, _, err := r.Login(ctx)
	if err != nil {
		return nil, err
	}
	owners := []string{""} // the user
	orgs, resp, err := r.c.Organizations.List(ctx, "", &github.ListOptions{PerPage: 100})
	if err != nil {
		return nil, wrap("list orgs", resp, err)
	}
	for _, o := range orgs {
		owners = append(owners, o.GetLogin())
	}
	var out []Package
	container := "container"
	for _, owner := range owners {
		opts := &github.PackageListOptions{PackageType: &container, ListOptions: github.ListOptions{PerPage: 100}}
		var ps []*github.Package
		var resp *github.Response
		var err error
		if owner == "" {
			ps, resp, err = r.c.Users.ListPackages(ctx, "", opts)
		} else {
			ps, resp, err = r.c.Organizations.ListPackages(ctx, owner, opts)
		}
		if err != nil {
			if owner == "" {
				return nil, wrap("list packages", resp, err)
			}
			continue // an org that hides its packages from this token
		}
		for _, p := range ps {
			pkg := Package{Owner: p.GetOwner().GetLogin(), Name: p.GetName(), Org: owner != ""}
			if pkg.Owner == "" {
				pkg.Owner = owner
				if owner == "" {
					pkg.Owner = login
				}
			}
			out = append(out, pkg)
		}
	}
	return out, nil
}

// ImageTags lists a container package's tags, newest version first.
func (r *REST) ImageTags(ctx context.Context, p Package) ([]string, error) {
	var vs []*github.PackageVersion
	var resp *github.Response
	var err error
	if p.Org {
		vs, resp, err = r.c.Organizations.PackageGetAllVersions(ctx, p.Owner, "container", p.Name, &github.PackageListOptions{ListOptions: github.ListOptions{PerPage: 30}})
	} else {
		vs, resp, err = r.c.Users.ListPackageVersions(ctx, "container", p.Name, &github.ListPackageVersionsOptions{ListOptions: github.ListOptions{PerPage: 30}})
	}
	if err != nil {
		return nil, wrap("list image tags", resp, err)
	}
	var tags []string
	for _, v := range vs {
		if m, ok := v.GetMetadata(); ok && m != nil && m.Container != nil {
			tags = append(tags, m.Container.Tags...)
		}
	}
	return tags, nil
}

// BranchSHA resolves only a branch, never a tag or abbreviated commit.
func (r *REST) BranchSHA(ctx context.Context, owner, repo, branch string) (string, error) {
	ref, resp, err := r.c.Git.GetRef(ctx, owner, repo, "heads/"+branch)
	if err != nil {
		return "", wrap("get branch ref", resp, err)
	}
	return ref.GetObject().GetSHA(), nil
}

// ErrBaseChanged means a proposal lost its expected base before publication.
var ErrBaseChanged = errors.New("base branch changed")

// DraftFilePR publishes a commit on a new branch. Creating the ref after
// the commit means even a branch name collision can never update a ref.
func (r *REST) DraftFilePR(ctx context.Context, owner, repo, head, base, tip, title, body string, file FileChange) (PR, error) {
	if head == base {
		return PR{}, fmt.Errorf("proposal branch equals base")
	}
	sha, err := r.createCommit(ctx, owner, repo, tip, title, []*github.TreeEntry{{
		Path: new(file.Path), Mode: new("100644"), Type: new("blob"), Content: new(string(file.Content)),
	}})
	if err != nil {
		return PR{}, err
	}
	current, err := r.BranchSHA(ctx, owner, repo, base)
	if err != nil {
		return PR{}, err
	}
	if current != tip {
		return PR{}, ErrBaseChanged
	}
	if _, resp, err := r.c.Git.CreateRef(ctx, owner, repo, github.CreateRef{Ref: "refs/heads/" + head, SHA: sha}); err != nil {
		return PR{}, wrap("create proposal branch", resp, err)
	}
	p, resp, err := r.c.PullRequests.Create(ctx, owner, repo, github.CreatePullRequest{
		Title: new(title), Head: head, Base: base, Body: new(body), Draft: new(true),
	})
	if err != nil {
		return PR{}, wrap("create draft pull request", resp, err)
	}
	return PR{Number: p.GetNumber(), URL: p.GetHTMLURL(), Created: true}, nil
}
