package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// remoteConfig is a config setup took from a file in GitHub.
type remoteConfig struct {
	cfg    *config.Config
	data   []byte
	src    configsync.Source
	commit string
}

// sourceChoices are the two ways a host's config can come about.
var sourceChoices = []clikit.Item{
	{Label: "Link GitHub", Hint: "sign in, pick your config file; images pull with the same sign-in", Command: "runner-warden config source"},
	{Label: "I don't want to use GitHub", Hint: "the config stays on this host", Command: "runner-warden config source --off"},
}

// setupLink is setup's GitHub sign-in: made once, when the config or the
// image comes from GitHub, then stored as the instance's link and used as
// its token.
type setupLink struct {
	renewal           ghlink.Renewal
	token, via, login string
	scopes            []string
}

// setupScopes is what setup's sign-in asks for: the link's scopes, plus
// what the service needs to register runners and sweep labels.
var setupScopes = []string{"repo", "read:packages", "admin:org", "workflow"}

func (l *setupLink) browser(ctx context.Context, out io.Writer) (browser, error) {
	if l.token == "" {
		step(out, "Link GitHub")
		t, via, err := signIn(ctx, out, setupScopes)
		if err != nil {
			return nil, err
		}
		rest, err := gh.NewREST(t.Token)
		if err != nil {
			return nil, err
		}
		login, scopes, err := rest.Login(ctx)
		if err != nil {
			return nil, fmt.Errorf("GitHub refused the sign-in: %w", err)
		}
		l.token, l.via, l.login, l.scopes = t.Token, via, login, scopes
		l.renewal = t.Renewal
		fmt.Fprintf(out, "  %s signed in to GitHub as %s\n", ui.Mark("ok"), ui.Bold(login))
	}
	rest, err := gh.NewREST(l.token)
	if err != nil {
		return nil, err
	}
	return restBrowser{rest}, nil
}

// save stores the sign-in as the instance's link.
func (l *setupLink) save(out io.Writer, instance string) error {
	if l.token == "" {
		return nil
	}
	if err := ghlink.Save(instance, ghlink.Link{Login: l.login, Token: l.token, Renewal: l.renewal, Scopes: l.scopes, Via: l.via, LinkedAt: time.Now()}); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s GitHub linked as %s: config and ghcr.io images use it\n", ui.Mark("ok"), l.login)
	return nil
}

// setupConfigSource is setup's first question on a new host: link a config
// file in GitHub, or build one here. nil means build one here.
func setupConfigSource(ctx context.Context, out io.Writer, o setupOpts, interactive bool, link *setupLink) (*remoteConfig, error) {
	req := configsync.LinkRequest{Repo: o.configRepo, Path: o.configPath, Ref: o.configRef}
	if req.Repo == "" && req.Path == "" {
		if !interactive {
			return nil, nil
		}
		step(out, "Config")
		i, err := clikit.Select(ui, "Where should this host's config come from?", sourceChoices)
		if errors.Is(err, clikit.ErrCancelled) {
			return nil, exitCode(130)
		}
		if err != nil || i == 1 {
			return nil, err
		}
		b, err := link.browser(ctx, out)
		if err != nil {
			return nil, err
		}
		if err := pickConfigFile(ctx, b, &req); err != nil {
			return nil, err
		}
	}
	if req.Repo == "" || req.Path == "" {
		return nil, errors.New("--config-repo and --config-path go together")
	}
	if _, err := link.browser(ctx, out); err != nil {
		return nil, err
	}
	rest, err := gh.NewREST(link.token)
	if err != nil {
		return nil, err
	}
	src := configsync.Source{Repo: req.Repo, Path: req.Path, Ref: req.Ref}
	if src.Ref == "" {
		if src.Ref, err = rest.DefaultBranch(ctx, src.Owner(), src.Name()); err != nil {
			return nil, fmt.Errorf("%s: %w", src.Repo, err)
		}
	}
	if err := src.Validate(); err != nil {
		return nil, err
	}
	sha, err := rest.CommitSHA(ctx, src.Owner(), src.Name(), src.Ref)
	if err != nil {
		return nil, fmt.Errorf("%s@%s: %w", src.Repo, src.Ref, err)
	}
	data, _, err := rest.GetFile(ctx, src.Owner(), src.Name(), src.Path, sha)
	if err != nil {
		return nil, fmt.Errorf("%s/%s: %w", src.Repo, src.Path, err)
	}
	cfg, err := loadConfigBytes(data)
	if err != nil {
		return nil, fmt.Errorf("%s/%s is not a valid runner-warden config: %w", src.Repo, src.Path, err)
	}
	fmt.Fprintf(out, "  %s config from %s/%s@%s (commit %s): instance %s, prefix %s\n",
		ui.Mark("ok"), src.Repo, src.Path, src.Ref, configsync.Short(sha), cfg.Instance, cfg.Prefix)
	fmt.Fprintf(out, "  %s the service checks it every %s and applies new versions; `runner-warden config source` changes this\n",
		ui.Mark("item"), src.Every())
	return &remoteConfig{cfg: cfg, data: data, src: src, commit: sha}, nil
}

// loadConfigBytes is config.Load for a file's contents.
func loadConfigBytes(data []byte) (*config.Config, error) {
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
	return config.Load(f.Name())
}
