package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/docker/docker/api/types/registry"
	dockerclient "github.com/docker/docker/client"
	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/config"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/registryauth"
)

// Where an instance keeps its files. Replaced in tests.
var (
	instanceDir      = func(inst string) string { return filepath.Join(config.EtcDir, inst) }
	registryAuthPath = func(inst string) string { return filepath.Join(instanceDir(inst), registryauth.FileName) }
)

// registryLogin checks a sign-in against its registry. Replaced in tests.
var registryLogin = func(ctx context.Context, socket string, auth registry.AuthConfig) error {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+socket), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()
	_, err = cli.RegistryLogin(ctx, auth)
	return err
}

func registryCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "registry",
		Short: "Sign in to image registries, to pull private runner images",
		Long: `runner-warden pulls runner images anonymously unless it has a sign-in for the
image's registry. Sign-ins are kept per instance in a root-only file beside
the config, used for pulls and builds, and take effect without a restart.

Each machine keeps its own: on a [[linux.host]], run the login there too.`,
	}
	c.AddCommand(registryLoginCmd(), registryLogoutCmd(), registryListCmd())
	return c
}

func registryLoginCmd() *cobra.Command {
	var user string
	var passwordStdin, githubToken, noVerify bool
	c := &cobra.Command{
		Use:   "login <registry>",
		Short: "Store a sign-in for a registry, e.g. ghcr.io",
		Example: `  # GitHub's registry, with a token that has read:packages
  gh auth token | sudo runner-warden registry login ghcr.io -u my-user --password-stdin

  # GitHub's registry, with the token this instance already uses
  sudo runner-warden registry login ghcr.io --github-token`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := registryauth.NormalizeHost(args[0])
			if host == "" || strings.ContainsAny(host, " \t") {
				return fmt.Errorf("%q is not a registry host", args[0])
			}
			if passwordStdin == githubToken {
				return errors.New("pass one of --password-stdin and --github-token (a password is never taken as an argument)")
			}
			// Works before the first setup too (with --instance), so a
			// private image can be signed in to ahead of it.
			inst, err := resolveInstance()
			if err != nil {
				return err
			}
			socket := "/var/run/docker.sock"
			tokenFile := filepath.Join(instanceDir(inst), "token") // a path, not a credential
			if cfg, err := config.Load(config.Path(inst)); err == nil {
				socket, tokenFile = cfg.Linux.DockerSocket, cfg.GitHub.TokenFile
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			var secret string
			if githubToken {
				if secret, err = gh.Token(tokenFile); err != nil {
					return fmt.Errorf("this instance's GitHub token: %w", err)
				}
				if user == "" {
					user = "token" // GitHub's registry reads only the token
				}
			} else {
				b, err := io.ReadAll(bufio.NewReader(cmd.InOrStdin()))
				if err != nil {
					return err
				}
				secret = strings.TrimSpace(string(b))
			}
			if user == "" {
				return errors.New("pass the user name with -u")
			}
			if secret == "" {
				return errors.New("the password or token is empty")
			}
			if !noVerify {
				auth := registry.AuthConfig{Username: user, Password: secret, ServerAddress: host}
				if err := registryLogin(cmd.Context(), socket, auth); err != nil {
					return fmt.Errorf("%s refused the sign-in, nothing stored: %w", host, err)
				}
			}
			path := registryAuthPath(inst)
			store, err := registryauth.Load(path)
			if err != nil {
				return err
			}
			store[host] = registryauth.Entry{Username: user, Password: secret}
			if err := store.Save(path); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Signed in to %s as %s. Pulls and builds use it from now on.\n", host, user)
			return nil
		},
	}
	f := c.Flags()
	f.StringVarP(&user, "username", "u", "", "user name at the registry")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the password or token from stdin")
	f.BoolVar(&githubToken, "github-token", false, "use this instance's GitHub token (it needs read:packages for ghcr.io)")
	f.BoolVar(&noVerify, "no-verify", false, "store the sign-in without checking it against the registry")
	return c
}

func registryLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout <registry>",
		Short: "Forget a registry's sign-in",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			inst, err := resolveInstance()
			if err != nil {
				return err
			}
			host := registryauth.NormalizeHost(args[0])
			path := registryAuthPath(inst)
			store, err := registryauth.Load(path)
			if err != nil {
				return err
			}
			if _, ok := store[host]; !ok {
				return fmt.Errorf("no sign-in stored for %s", host)
			}
			delete(store, host)
			if err := store.Save(path); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Signed out of %s.\n", host)
			return nil
		},
	}
}

func registryListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the registries with a sign-in (never the passwords)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := resolveInstance()
			if err != nil {
				return err
			}
			store, err := registryauth.Load(registryAuthPath(inst))
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(store) == 0 {
				fmt.Fprintln(out, "No sign-ins: every pull is anonymous.")
				return nil
			}
			for _, h := range store.Hosts() {
				fmt.Fprintf(out, "%s\t%s\n", h, store[h].Username)
			}
			return nil
		},
	}
}
