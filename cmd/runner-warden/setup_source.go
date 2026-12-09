package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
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
	{Label: "Link GitHub", Hint: "pick a runner-warden config file you keep in a repo", Command: "runner-warden setup --config-repo OWNER/NAME --config-path FILE"},
	{Label: "I don't want to use GitHub", Hint: "answer a few questions; the config stays on this host", Command: "runner-warden setup"},
}

// setupConfigSource is setup's first question on a new host: link a config
// file in GitHub, or build one here. nil means build one here.
func setupConfigSource(ctx context.Context, out io.Writer, o setupOpts, interactive bool) (*remoteConfig, error) {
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
		if err := pickConfigFile(ctx, out, &req); err != nil {
			return nil, err
		}
	}
	if req.Repo == "" || req.Path == "" {
		return nil, errors.New("--config-repo and --config-path go together")
	}
	token, err := userGitHubToken(ctx)
	if err != nil {
		return nil, err
	}
	rest, err := gh.NewREST(token)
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
