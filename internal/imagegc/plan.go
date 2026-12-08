package imagegc

import (
	"context"
	"time"

	"github.com/docker/docker/api/types"
)

// Plan is what a pass would remove now, for `runner-warden cleanup`.
type Plan struct {
	Images          int      `json:"images"`
	ImageBytes      int64    `json:"image_bytes"`
	ImageRefs       []string `json:"image_refs,omitempty"`
	BuildCacheBytes int64    `json:"build_cache_bytes"` // -1 when Docker can't say
	Volumes         []string `json:"volumes,omitempty"` // only when volume gc is on
	VolumesEnabled  bool     `json:"volumes_enabled,omitempty"`
}

// RunOptions picks the parts of a pass. A scheduled pass runs every part
// (volumes only when volume gc is on); a person may pick some.
type RunOptions struct {
	Images     bool
	BuildCache bool
	Volumes    bool // still only when volume gc is on
}

// All is every part.
var All = RunOptions{Images: true, BuildCache: true, Volumes: true}

// diskUsager is the optional Docker call that sizes the build cache.
type diskUsager interface {
	DiskUsage(ctx context.Context, opts types.DiskUsageOptions) (types.DiskUsage, error)
}

// Plan lists what a pass would remove now, removing nothing. Image sizes
// count shared layers once per image, so they can add up to more than a
// pass frees.
func (c *Collector) Plan(ctx context.Context) (Plan, error) {
	p := Plan{BuildCacheBytes: -1, VolumesEnabled: c.cfg.Volumes.Enabled}
	cands, err := c.candidates(ctx)
	if err != nil {
		return p, err
	}
	for _, cand := range cands {
		p.Images++
		p.ImageBytes += cand.size
		p.ImageRefs = append(p.ImageRefs, cand.refs...)
	}
	if du, ok := c.cfg.Docker.(diskUsager); ok && c.cfg.UnusedFor > 0 {
		if u, err := du.DiskUsage(ctx, types.DiskUsageOptions{Types: []types.DiskUsageObject{types.BuildCacheObject}}); err == nil {
			cutoff := c.cfg.Now().Add(-c.cfg.UnusedFor)
			p.BuildCacheBytes = 0
			for _, r := range u.BuildCache {
				if r == nil || r.InUse || r.Shared {
					continue
				}
				last := r.CreatedAt
				if r.LastUsedAt != nil {
					last = *r.LastUsedAt
				}
				if last.Before(cutoff) {
					p.BuildCacheBytes += r.Size
				}
			}
		}
	}
	if c.cfg.Volumes.Enabled {
		vs, err := c.volumeCandidates(ctx)
		if err != nil {
			return p, err
		}
		for _, v := range vs {
			p.Volumes = append(p.Volumes, v.name)
		}
	}
	return p, nil
}

type volCandidate struct {
	name    string
	created time.Time
}

// DiskFree is the free and total bytes of Docker's data disk; -1 when
// unknown.
func (c *Collector) DiskFree(ctx context.Context) (free, size int64) {
	info, err := c.cfg.Docker.Info(ctx)
	if err != nil {
		return -1, 0
	}
	free, size, _ = diskFree(info.DockerRootDir)
	return free, size
}
