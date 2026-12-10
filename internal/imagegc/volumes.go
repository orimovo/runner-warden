package imagegc

import (
	"context"
	"os"
	"path"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/naming"
)

// roleRunner is the role label of a runner container (see the docker backend).
const roleRunner = "runner"

// VolumeConfig configures the volume part of a pass. The zero value leaves
// every volume alone.
//
// Unlike the rest of runner-warden this reaches volumes without our labels:
// what jobs leave behind is mostly unlabelled (a named volume first mentioned
// in a container create, like a buildx builder's state, is made by dockerd,
// not through the proxy; so is the anonymous volume of a container a job
// removed itself). Hence opt-in, and only ever volumes no container uses.
type VolumeConfig struct {
	Enabled bool
	MinAge  time.Duration // a volume younger than this stays
	Keep    []string      // path.Match globs on volume names that always stay
	DryRun  bool          // log what would be removed, remove nothing
}

// pruneVolumes removes volumes that no container, running or stopped, uses.
// It needs no pull gate: a volume holds no image content.
//
// A volume goes only when all of these hold:
//   - Docker lists it as dangling and no container in our own listing mounts
//     it, and the unforced remove (which Docker refuses for a volume in use)
//     succeeds
//   - it uses the local driver without options (anything else points at data
//     that is not Docker's to reclaim)
//   - its name matches no Keep glob
//   - it is older than MinAge, and older than every runner container on this
//     host: a job in flight can only have created volumes after its runner
//     started, so nothing a live job made is touched even between two of its
//     containers
func (c *Collector) pruneVolumes(ctx context.Context, res *Result) error {
	vs, err := c.volumeCandidates(ctx)
	if err != nil {
		return err
	}
	for _, v := range vs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.cfg.Volumes.DryRun {
			c.log.Info("volume gc would remove volume", "volume", v.name, "created", v.created)
			res.Volumes = append(res.Volumes, v.name)
			continue
		}
		core.CmdLog(ctx, "docker volume rm %s", v.name)
		if err := c.cfg.Docker.VolumeRemove(ctx, v.name, false); err != nil {
			// In use after all (a container took it since the listing): leave it.
			c.log.Info("volume gc kept volume", "volume", v.name, "error", err.Error())
			core.CmdLog(ctx, "  kept: %s", err.Error())
			res.VolumesFailed++
			continue
		}
		c.log.Info("volume gc removed volume", "volume", v.name, "created", v.created)
		res.Volumes = append(res.Volumes, v.name)
	}
	return nil
}

// volumeCandidates lists the volumes a pass may remove, by the rules above.
func (c *Collector) volumeCandidates(ctx context.Context) ([]volCandidate, error) {
	now := c.cfg.Now()
	conts, err := c.cfg.Docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	cutoff := now.Add(-c.cfg.Volumes.MinAge)
	attached := map[string]bool{}
	for _, ct := range conts {
		for _, m := range ct.Mounts {
			if m.Type == mount.TypeVolume {
				attached[m.Name] = true
			}
		}
		if ct.Labels[naming.MetaManaged] == "1" && ct.Labels[naming.MetaRole] == roleRunner {
			if started := time.Unix(ct.Created, 0); started.Before(cutoff) {
				cutoff = started
			}
		}
	}
	vs, err := c.cfg.Docker.VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(filters.Arg("dangling", "true"))})
	if err != nil {
		return nil, err
	}
	var out []volCandidate
	for _, v := range vs.Volumes {
		if v == nil || attached[v.Name] || v.Driver != "local" || len(v.Options) > 0 || c.keepVolume(v.Name) {
			continue
		}
		// No readable creation time means we cannot tell: keep it.
		created, err := time.Parse(time.RFC3339, v.CreatedAt)
		if err != nil || !created.Before(cutoff) {
			continue
		}
		out = append(out, volCandidate{name: v.Name, created: created})
	}
	return out, nil
}

func (c *Collector) keepVolume(name string) bool {
	for _, g := range c.cfg.Volumes.Keep {
		if ok, err := path.Match(g, name); err != nil || ok {
			return true // a glob we cannot read protects everything
		}
	}
	return false
}

// lastPass is when the previous pass ran, read from the stamp file so that the
// Interval timer survives restarts: a daemon restarted more often than Interval
// (updates, config edits) would otherwise never reach it. With no stamp the
// clock starts now, as it does without a stamp file.
func (c *Collector) lastPass() time.Time {
	now := c.cfg.Now()
	if c.cfg.Stamp == "" {
		return now
	}
	if b, err := os.ReadFile(c.cfg.Stamp); err == nil {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err == nil && !t.After(now) {
			return t
		}
	}
	c.markPass(now)
	return now
}

func (c *Collector) markPass(t time.Time) {
	if c.cfg.Stamp == "" {
		return
	}
	if err := os.WriteFile(c.cfg.Stamp, []byte(t.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		c.log.Warn("image gc stamp not written", "error", err.Error())
	}
}
