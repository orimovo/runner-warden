package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	dockerclient "github.com/docker/docker/client"

	"github.com/orimovo/runner-warden/images"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/registryauth"
)

// ghcr is GitHub's registry: the one an instance's GitHub token can sign in to.
const ghcr = "ghcr.io"

// imageSetup is what the image step leaves for the install step to write,
// once the plan is confirmed.
type imageSetup struct {
	examplePath string // where to write the example Dockerfile; "" for none
	loginHost   string // registry to store the GitHub token for; "" for none
	// fromGitHub: the person chose to pick one of their ghcr.io images,
	// which needs the GitHub sign-in setup makes next.
	fromGitHub bool
}

// chooseImage settles the default Linux runner image: from the flags, else
// what the config already names, else by asking. Left unset, the config's
// default (GitHub's own runner image) applies.
func chooseImage(out io.Writer, in *bufio.Reader, cfg *config.Config, o setupOpts, interactive bool) (imageSetup, error) {
	var s imageSetup
	l := &cfg.Linux
	if !l.Enabled {
		return s, nil
	}
	given := 0
	for _, set := range []bool{o.image != "", o.baseImage != "", o.dockerfile != "", o.exampleDockerfile} {
		if set {
			given++
		}
	}
	inst := cfg.Instance
	if inst == "" {
		inst = cfg.Prefix
	}
	example := func() {
		path := filepath.Join(instanceDir(inst), "Dockerfile")
		if _, err := os.Stat(path); err == nil {
			l.SetRunnerImage("", "", path, "") // keep the file that is there, edits and all
			return
		}
		s.examplePath = path
		l.SetRunnerImage("", "", path, images.ExampleDockerfile)
	}
	switch {
	case given > 1:
		return s, errors.New("pass only one of --image, --base-image, --dockerfile and --example-dockerfile")
	case o.image != "":
		l.SetRunnerImage(o.image, "", "", "")
	case o.baseImage != "":
		l.SetRunnerImage("", o.baseImage, "", "")
	case o.dockerfile != "":
		p, err := filepath.Abs(o.dockerfile)
		if err != nil {
			return s, fmt.Errorf("--dockerfile: %w", err)
		}
		l.SetRunnerImage("", "", p, "")
	case o.exampleDockerfile:
		example()
	case l.Image != "" || l.Base != "" || l.Dockerfile != "":
		// Already chosen: a re-run never asks again.
	case interactive:
		step(out, "Runner image")
		fmt.Fprintf(out, `What Linux jobs run in. To change it later, edit [linux] in the config.
  1  GitHub's runner image as it is (%s)
  2  an image of yours that already holds the Actions runner
  3  a Debian or Ubuntu image, e.g. ubuntu:24.04: runner-warden adds the runner
  4  a Dockerfile of yours: an example to edit is written to %s
  5  one of your images at ghcr.io: signs in to GitHub and lists them
`, config.DefaultLinuxImage, filepath.Join(instanceDir(inst), "Dockerfile"))
		for done := false; !done; {
			done = true
			switch prompt(out, in, "Choice [1]") {
			case "", "1":
			case "2":
				l.SetRunnerImage(prompt(out, in, "Image, e.g. ghcr.io/my-org/my-runner:1"), "", "", "")
				done = l.Image != ""
			case "3":
				base := prompt(out, in, "Base image [ubuntu:24.04]")
				if base == "" {
					base = "ubuntu:24.04"
				}
				l.SetRunnerImage("", base, "", "")
			case "4":
				example()
			case "5":
				s.fromGitHub = true
			default:
				done = false
			}
		}
	}
	return s, nil
}

// imageAccess asks the registry whether ref can be pulled with auth, without
// pulling it. Replaced in tests.
var imageAccess = func(ctx context.Context, socket, ref, auth string) error {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+socket), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()
	_, err = cli.DistributionInspect(ctx, ref, auth)
	return err
}

// imageLocal reports whether ref is in the local Docker already: an image
// built on this host and never pushed is fine to run from. Replaced in tests.
var imageLocal = func(ctx context.Context, socket, ref string) bool {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+socket), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return false
	}
	defer func() { _ = cli.Close() }()
	_, err = cli.ImageInspect(ctx, ref)
	return err == nil
}

// refused reports whether a registry turned the request down for want of a
// sign-in, as opposed to being unreachable.
func refused(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"denied", "unauthorized", "authentication required", "no basic auth credentials"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// checkImageAccess makes sure the chosen image (or base image) can be pulled
// before anything is installed. A private image at GitHub's registry that the
// instance's own token can read gets that token as its sign-in, on a yes; any
// other refusal stops setup with the command that fixes it.
func checkImageAccess(ctx context.Context, out io.Writer, in *bufio.Reader, cfg *config.Config, token string, s *imageSetup, interactive, ghcrLogin bool) error {
	ref := cfg.Linux.Image
	if cfg.Linux.Base != "" {
		ref = cfg.Linux.Base
	}
	if !cfg.Linux.Enabled || cfg.Linux.Dockerfile != "" || ref == "" {
		return nil // a Dockerfile's FROM line is checked by its build
	}
	host := registryauth.HostOf(ref)
	if host == "" {
		return fmt.Errorf("%q is not an image reference", ref)
	}
	store, err := registryauth.Load(registryAuthPath(cfg.Instance))
	if err != nil {
		return err
	}
	err = imageAccess(ctx, cfg.Linux.DockerSocket, ref, store.PullAuth(ref))
	if err == nil {
		fmt.Fprintf(out, "✓ runner image %s can be pulled\n", ref)
		return nil
	}
	if !refused(err) {
		fmt.Fprintf(out, "! could not check runner image %s: %v\n", ref, err)
		return nil
	}
	if imageLocal(ctx, cfg.Linux.DockerSocket, ref) {
		fmt.Fprintf(out, "! runner image %s cannot be pulled; the copy on this host is used\n", ref)
		return nil
	}
	login := fmt.Sprintf("sudo runner-warden --instance %s registry login %s -u <user> --password-stdin", cfg.Instance, host)
	if host != ghcr {
		fmt.Fprintf(out, "✗ %s refused the pull of %s: the image is private or does not exist.\n   sign in, then re-run setup:\n   %s\n", host, ref, login)
		return exitCode(2)
	}
	withToken := registryauth.Store{host: {Username: "token", Password: token}}
	if err := imageAccess(ctx, cfg.Linux.DockerSocket, ref, withToken.PullAuth(ref)); err != nil {
		fmt.Fprintf(out, "✗ %s refused the pull of %s, with this instance's GitHub token too.\n   give the token package access, as your user: gh auth refresh -h github.com -s read:packages\n   or sign in with another token: %s\n   then re-run setup\n", host, ref, login)
		return exitCode(2)
	}
	if cfg.GitHub.Registry != config.RegistryOff {
		// Pulls from ghcr.io use the GitHub sign-in by default: nothing to
		// store (github.registry = "off" turns that off).
		fmt.Fprintf(out, "✓ runner image %s is private; it is pulled with the GitHub sign-in\n", ref)
		return nil
	}
	fmt.Fprintf(out, "%s is private; this instance's GitHub token can read it.\n", ref)
	q := "Use the token to pull images from " + host + "?"
	if _, ok := store[host]; ok {
		q = "Replace the stored sign-in for " + host + " with the token?"
	}
	switch {
	case ghcrLogin:
	case interactive && confirm(out, in, q):
	default:
		// Never stored unasked: it lets jobs use every private image the
		// token can read that linux.allowed_images lets a repo pick.
		fmt.Fprintf(out, "   to use the token, re-run setup with --ghcr-login; or sign in with a narrower one, then re-run setup:\n   %s\n", login)
		return exitCode(2)
	}
	s.loginHost = host
	fmt.Fprintf(out, "✓ runner image %s can be pulled with the GitHub token\n", ref)
	return nil
}

// apply writes what the image step decided: the example Dockerfile, and the
// GitHub token as a registry sign-in.
func (s imageSetup) apply(out io.Writer, cfg *config.Config, token string) error {
	if s.examplePath != "" {
		if err := os.MkdirAll(filepath.Dir(s.examplePath), 0o750); err != nil {
			return err
		}
		f, err := os.OpenFile(s.examplePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // a Dockerfile holds no secret
		switch {
		case errors.Is(err, os.ErrExist): // written since the plan: keep it
		case err != nil:
			return err
		default:
			_, werr := f.WriteString(images.ExampleDockerfile)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return werr
			}
			fmt.Fprintf(out, "✓ example Dockerfile %s (edit it, then restart the service)\n", s.examplePath)
		}
	}
	if s.loginHost != "" {
		path := registryAuthPath(cfg.Instance)
		store, err := registryauth.Load(path)
		if err != nil {
			return err
		}
		store[s.loginHost] = registryauth.Entry{Username: "token", Password: token}
		if err := store.Save(path); err != nil {
			return err
		}
		fmt.Fprintf(out, "✓ signed in to %s with the GitHub token\n", s.loginHost)
	}
	return nil
}
