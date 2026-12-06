package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/docker/docker/api/types/build"

	"github.com/orimovo/runner-warden/internal/pulllock"
)

// builtHere reports whether runner-warden builds ref itself.
func (b *Backend) builtHere(ref string) bool {
	_, ok := b.cfg.Builds[ref]
	return ok
}

// fromImage is the image a Dockerfile's first FROM line names.
func fromImage(dockerfile string) string {
	for _, line := range strings.Split(dockerfile, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.EqualFold(f[0], "FROM") {
			return f[1]
		}
	}
	return ""
}

// build builds tag from a one-file context holding dockerfile. An image it is
// built FROM that runner-warden also builds (a [[linux.build]] on top of
// linux.base) is built first when missing. It holds the shared pull lock,
// like a pull, so image GC never runs mid-build. The registry sign-ins go
// along, for a private image in the FROM line. fresh rebuilds without the
// cache and pulls the FROM image again.
func (b *Backend) build(ctx context.Context, tag, dockerfile string, fresh bool) error {
	if parent := fromImage(dockerfile); parent != tag {
		if pdf, ok := b.cfg.Builds[parent]; ok {
			if _, err := b.api.ImageInspect(ctx, parent); err != nil {
				if err := b.build(ctx, parent, pdf, false); err != nil {
					return err
				}
			}
		}
	}
	if b.cfg.StateDir != "" {
		if err := mkdirAll(b.runnersDir()); err != nil {
			return err
		}
		l, err := pulllock.New(PullLockPath(b.cfg.StateDir)).RLock(ctx)
		if err != nil {
			return err
		}
		defer l.Close()
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(dockerfile))}); err != nil {
		return err
	}
	if _, err := tw.Write([]byte(dockerfile)); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	b.log.Info("building runner image", "image", tag)
	resp, err := b.api.ImageBuild(ctx, &buf, build.ImageBuildOptions{
		Tags: []string{tag}, Remove: true, ForceRemove: true,
		// A parent runner-warden built itself exists only locally.
		NoCache: fresh, PullParent: fresh && !b.builtHere(fromImage(dockerfile)),
		Labels:      map[string]string{"io.github.kylepantall.runner-warden.build": "1"},
		AuthConfigs: b.auths().BuildAuth(),
	})
	if err != nil {
		return fmt.Errorf("build %s: %w", tag, err)
	}
	defer resp.Body.Close()
	// The build streams JSON messages; a failure arrives as one with error.
	dec := json.NewDecoder(resp.Body)
	var last string
	for {
		var m struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("build %s: %w", tag, err)
		}
		if m.Error != "" {
			return fmt.Errorf("build %s: %s", tag, m.Error)
		}
		if m.Stream != "" {
			last = m.Stream
		}
	}
	if _, err := b.api.ImageInspect(ctx, tag); err != nil {
		return fmt.Errorf("build %s: no image after the build (%s): %w", tag, last, err)
	}
	return nil
}
