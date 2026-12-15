package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// The "Link GitHub" wizard: one sign-in that the service keeps and uses to
// read its config and to pull ghcr.io images, here and on linked hosts.

// signIn signs the person in to GitHub for scopes (nil: ghlink.Scopes):
// runner-warden's own sign-in (a code to enter at GitHub) when this build
// has one, else the GitHub CLI's.
func signIn(ctx context.Context, out io.Writer, scopes []string) (ghlink.Credentials, string, error) {
	if ghlink.HasOwnSignIn() {
		dc, err := ghlink.StartDevice(ctx, scopes)
		if err != nil {
			return ghlink.Credentials{}, "", err
		}
		fmt.Fprintf(out, "\n  Open %s and enter the code %s\n\n", ui.Bold(dc.VerificationURI), ui.Paint(clikit.Palette.Accent, ui.Bold(dc.UserCode)))
		sp := clikit.Spin(ui, "waiting for you to approve runner-warden at GitHub")
		token, err := ghlink.WaitDevice(ctx, dc)
		sp.Stop(err == nil, "")
		return token, ghlink.ViaDevice, err
	}
	sudoUser := ""
	if u := os.Getenv("SUDO_USER"); u != "" && os.Geteuid() == 0 {
		sudoUser = u
	}
	token, err := ghlink.GHLogin(ctx, sudoUser, scopes, func(t string) ([]string, error) {
		rest, err := gh.NewREST(t)
		if err != nil {
			return nil, err
		}
		_, s, err := rest.Login(ctx)
		return s, err
	})
	return ghlink.Credentials{Token: token}, ghlink.ViaGH, err
}

// ensureLinked makes sure the service has a GitHub sign-in: an existing one
// is kept if the person says so. It returns a browser over that sign-in.
func ensureLinked(ctx context.Context, out io.Writer, cl *hookapi.Client) (browser, error) {
	if l := currentLink(ctx, cl); l != nil {
		ok, err := clikit.Confirm(ui, fmt.Sprintf("GitHub is linked as %s. Keep this sign-in?", ui.Bold(l.Login)), true)
		if errors.Is(err, clikit.ErrCancelled) {
			return nil, exitCode(130)
		}
		if err != nil {
			return nil, err
		}
		if ok {
			return daemonBrowser{cl}, nil
		}
	}
	token, via, err := signIn(ctx, out, nil)
	if err != nil {
		return nil, err
	}
	resp, err := cl.GitHubLink(ctx, hookapi.GitHubLinkRequest{Token: token.Token, Renewal: token.Renewal, Via: via})
	if err != nil {
		return nil, fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}
	fmt.Fprintf(out, "  %s signed in to GitHub as %s\n", ui.Mark("ok"), ui.Bold(resp.Link.Login))
	if len(resp.Missing) > 0 {
		fmt.Fprintf(out, "  %s the sign-in lacks %s: private repos or images may not be readable\n", ui.Mark("warn"), strings.Join(resp.Missing, ", "))
	}
	return daemonBrowser{cl}, nil
}

func currentLink(ctx context.Context, cl *hookapi.Client) *ghlink.Info {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var rep struct {
		GitHubLink *ghlink.Info `json:"github_link"`
	}
	if err := cl.Status(ctx, &rep); err != nil || rep.GitHubLink == nil || !rep.GitHubLink.Linked {
		return nil
	}
	return rep.GitHubLink
}

// unlinkGitHub removes the sign-in: "I don't want to use GitHub".
func unlinkGitHub(ctx context.Context, out io.Writer, cl *hookapi.Client) error {
	if currentLink(ctx, cl) == nil {
		return nil
	}
	resp, err := cl.GitHubLink(ctx, hookapi.GitHubLinkRequest{Off: true})
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	fmt.Fprintf(out, "  %s GitHub sign-in removed from this host\n", ui.Mark("ok"))
	return nil
}

// browser lists what a GitHub sign-in can see.
type browser interface {
	Repos(ctx context.Context) ([]gh.Repo, error)
	Files(ctx context.Context, repo, ref, suffix string) ([]string, error)
	Images(ctx context.Context) ([]gh.Package, error)
	Tags(ctx context.Context, p gh.Package) ([]string, error)
}

// restBrowser browses with a token in hand (setup, before the service runs).
type restBrowser struct{ r *gh.REST }

func (b restBrowser) Repos(ctx context.Context) ([]gh.Repo, error) { return b.r.ListMyRepos(ctx) }
func (b restBrowser) Files(ctx context.Context, repo, ref, suffix string) ([]string, error) {
	owner, name, _ := strings.Cut(repo, "/")
	return b.r.FindFiles(ctx, owner, name, ref, suffix)
}
func (b restBrowser) Images(ctx context.Context) ([]gh.Package, error) {
	return b.r.ListContainerImages(ctx)
}
func (b restBrowser) Tags(ctx context.Context, p gh.Package) ([]string, error) {
	return b.r.ImageTags(ctx, p)
}

// daemonBrowser browses through the service, which keeps the token.
type daemonBrowser struct{ cl *hookapi.Client }

func (b daemonBrowser) list(ctx context.Context, req hookapi.GitHubBrowseRequest) (hookapi.GitHubBrowseResponse, error) {
	r, err := b.cl.GitHubBrowse(ctx, req)
	if err != nil {
		return r, fmt.Errorf("daemon not reachable: %w", err)
	}
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	return r, nil
}

func (b daemonBrowser) Repos(ctx context.Context) ([]gh.Repo, error) {
	r, err := b.list(ctx, hookapi.GitHubBrowseRequest{What: "repos"})
	return r.Repos, err
}
func (b daemonBrowser) Files(ctx context.Context, repo, ref, suffix string) ([]string, error) {
	r, err := b.list(ctx, hookapi.GitHubBrowseRequest{What: "files", Repo: repo, Ref: ref, Suffix: suffix})
	return r.Files, err
}
func (b daemonBrowser) Images(ctx context.Context) ([]gh.Package, error) {
	r, err := b.list(ctx, hookapi.GitHubBrowseRequest{What: "images"})
	return r.Images, err
}
func (b daemonBrowser) Tags(ctx context.Context, p gh.Package) ([]string, error) {
	r, err := b.list(ctx, hookapi.GitHubBrowseRequest{What: "tags", Image: p})
	return r.Tags, err
}

func pick(title string, items []clikit.Item) (int, error) {
	i, err := clikit.Select(ui, title, items)
	if errors.Is(err, clikit.ErrCancelled) {
		return -1, exitCode(130)
	}
	return i, err
}

// pickConfigFile: pick a repo, then a .toml file in it.
func pickConfigFile(ctx context.Context, b browser, req *configsync.LinkRequest) error {
	repo, err := pickRepo(ctx, b)
	if err != nil {
		return err
	}
	full := repo.Owner + "/" + repo.Name
	sp := clikit.Spin(ui, "finding .toml files in "+full)
	files, err := b.Files(ctx, full, repo.DefaultBranch, ".toml")
	sp.Stop(err == nil && len(files) > 0, fmt.Sprintf("%d found", len(files)))
	if len(files) == 0 {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s has no .toml file on %s: add the config there first", full, repo.DefaultBranch)
	}
	items := make([]clikit.Item, len(files))
	for i, f := range files {
		items[i] = clikit.Item{Label: f}
	}
	i, err := pick("Pick your runner-warden config file", items)
	if err != nil {
		return err
	}
	req.Repo, req.Path, req.Ref = full, files[i], repo.DefaultBranch
	return nil
}

func pickRepo(ctx context.Context, b browser) (gh.Repo, error) {
	sp := clikit.Spin(ui, "listing your repos")
	all, err := b.Repos(ctx)
	sp.Stop(err == nil, fmt.Sprintf("%d repos", len(all)))
	if err != nil {
		return gh.Repo{}, err
	}
	var repos []gh.Repo
	var items []clikit.Item
	for _, r := range all {
		if r.Archived {
			continue
		}
		hint := "public"
		if r.Private {
			hint = "private"
		}
		repos = append(repos, r)
		items = append(items, clikit.Item{Label: r.Owner + "/" + r.Name, Hint: hint})
	}
	if len(repos) == 0 {
		return gh.Repo{}, errors.New("your GitHub sign-in sees no repos")
	}
	i, err := pick("Which repo holds the config? (/ to search)", items)
	if err != nil {
		return gh.Repo{}, err
	}
	return repos[i], nil
}

// pickImage: pick one of your ghcr.io images, then a tag. It returns the
// image reference.
func pickImage(ctx context.Context, b browser) (string, error) {
	sp := clikit.Spin(ui, "listing your images at ghcr.io")
	pkgs, err := b.Images(ctx)
	sp.Stop(err == nil && len(pkgs) > 0, fmt.Sprintf("%d images", len(pkgs)))
	if err != nil {
		return "", err
	}
	if len(pkgs) == 0 {
		return "", errors.New("your GitHub sign-in sees no images at ghcr.io")
	}
	items := make([]clikit.Item, len(pkgs))
	for i, p := range pkgs {
		items[i] = clikit.Item{Label: p.Image()}
	}
	i, err := pick("Which image do Linux jobs run in? (/ to search)", items)
	if err != nil {
		return "", err
	}
	p := pkgs[i]
	tags, err := b.Tags(ctx, p)
	if err != nil || len(tags) == 0 {
		return p.Image() + ":latest", nil //nolint:nilerr // no tags listed: take latest
	}
	items = make([]clikit.Item, len(tags))
	for i, t := range tags {
		items[i] = clikit.Item{Label: t}
	}
	j, err := pick("Which tag? (newest first)", items)
	if err != nil {
		return "", err
	}
	return p.Image() + ":" + tags[j], nil
}
