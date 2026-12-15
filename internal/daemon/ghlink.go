package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// githubLink stores the sign-in the CLI made (it runs as the person, so it
// cannot write the root-only file), after checking it with GitHub.
func (d *Daemon) githubLink(ctx context.Context, req hookapi.GitHubLinkRequest) hookapi.GitHubLinkResponse {
	if req.Off {
		if err := ghlink.Remove(d.cfg.Instance); err != nil {
			return hookapi.GitHubLinkResponse{Error: err.Error()}
		}
		d.log.Info("GitHub unlinked")
		return hookapi.GitHubLinkResponse{}
	}
	rest, err := gh.NewREST(req.Token)
	if err != nil {
		return hookapi.GitHubLinkResponse{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	login, scopes, err := rest.Login(ctx)
	if err != nil {
		return hookapi.GitHubLinkResponse{Error: "GitHub refused the sign-in: " + err.Error()}
	}
	via := req.Via
	if via == "" {
		via = ghlink.ViaDevice
	}
	l := ghlink.Link{Login: login, Token: req.Token, Renewal: req.Renewal, Scopes: scopes, Via: via, LinkedAt: time.Now()}
	if err := ghlink.Save(d.cfg.Instance, l); err != nil {
		return hookapi.GitHubLinkResponse{Error: err.Error()}
	}
	d.log.Info("GitHub linked", "login", login, "via", via, "scopes", scopes)
	if d.sync != nil {
		d.sync.Wake()
	}
	return hookapi.GitHubLinkResponse{Link: l.Info(), Missing: ghlink.Missing(scopes)}
}

// githubBrowse lists what the link can see, for the wizard.
func (d *Daemon) githubBrowse(ctx context.Context, req hookapi.GitHubBrowseRequest) hookapi.GitHubBrowseResponse {
	fail := func(err error) hookapi.GitHubBrowseResponse { return hookapi.GitHubBrowseResponse{Error: err.Error()} }
	tok := ghlink.Token(d.cfg.Instance)
	if tok == "" {
		return fail(errors.New("GitHub is not linked: run `runner-warden config source`"))
	}
	rest, err := gh.NewREST(tok)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out hookapi.GitHubBrowseResponse
	switch req.What {
	case "repos":
		out.Repos, err = rest.ListMyRepos(ctx)
	case "files":
		owner, name, ok := strings.Cut(req.Repo, "/")
		if !ok {
			return fail(fmt.Errorf("repo %q: want owner/name", req.Repo))
		}
		out.Files, err = rest.FindFiles(ctx, owner, name, req.Ref, req.Suffix)
	case "images":
		out.Images, err = rest.ListContainerImages(ctx)
	case "tags":
		out.Tags, err = rest.ImageTags(ctx, req.Image)
	default:
		return fail(fmt.Errorf("unknown list %q", req.What))
	}
	if err != nil {
		out.Error = err.Error()
	}
	return out
}
