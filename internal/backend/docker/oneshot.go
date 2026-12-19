package docker

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"

	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// PreinstallRust installs the repo's pinned toolchain into a scope's
// RUSTUP_HOME with a one-off container of the runner's image. An image that
// cannot be pulled falls back to the default, as a runner start does.
func (b *Backend) PreinstallRust(ctx context.Context, r toolchain.RustInstall) (toolchain.Outcome, error) {
	if r.Image != "" {
		if err := b.EnsureImage(ctx, r.Image); err != nil {
			r.Image = ""
		}
	}
	return toolchain.EnsureRust(ctx, b.RunOnce, r)
}

// RunOnce runs o to completion in a throwaway container: o.Dir is the only
// mount, at the same path, and the command runs as o.UID with no shell.
func (b *Backend) RunOnce(ctx context.Context, o toolchain.OneShot) (int, error) {
	img := o.Image
	if img == "" {
		img = b.cfg.Image
	}
	uid := b.runnerOwner()
	if o.UID > 0 {
		uid = o.UID
	}
	env := map[string]string{"HOME": "/home/runner", "USER": "runner"}
	for k, v := range o.Env {
		env[k] = v
	}
	cfg := &container.Config{
		Image:      img,
		User:       strconv.Itoa(uid) + ":" + strconv.Itoa(uid),
		Env:        sortedEnv(env),
		WorkingDir: o.Dir,
		Entrypoint: []string{o.Cmd[0]},
		Cmd:        o.Cmd[1:],
		Labels: map[string]string{
			naming.MetaManaged:  "1",
			naming.MetaInstance: b.cfg.Instance,
			naming.MetaHostID:   b.cfg.HostID,
			naming.MetaRole:     "toolchain",
		},
	}
	hc := &container.HostConfig{
		Binds:     []string{bind(o.Dir, o.Dir, false)},
		Resources: container.Resources{CgroupParent: b.cfg.Slice, CpusetCpus: o.CPUSet, Memory: o.MemBytes},
	}
	created, err := b.api.ContainerCreate(ctx, cfg, hc, &network.NetworkingConfig{}, nil, "")
	if err != nil {
		return -1, err
	}
	defer func() {
		_ = b.api.ContainerRemove(context.WithoutCancel(ctx), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if err := b.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		// The runtime cannot find the command: the image has no rustup.
		if strings.Contains(err.Error(), "executable file not found") || strings.Contains(err.Error(), "no such file or directory") {
			return 127, nil
		}
		return -1, err
	}
	waitc, errc := b.api.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case w := <-waitc:
		if w.Error != nil && w.Error.Message != "" {
			return -1, errors.New(w.Error.Message)
		}
		return int(w.StatusCode), nil
	case err := <-errc:
		return -1, err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}
