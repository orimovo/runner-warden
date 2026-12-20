package imagegc

import (
	"context"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
)

// Plan is what a pass would remove now, for `runner-warden cleanup`.
type Plan struct {
	Images          int      `json:"images"`
	ImageBytes      int64    `json:"image_bytes"`
	ImageRefs       []string `json:"image_refs,omitempty"`
	BuildCacheBytes int64    `json:"build_cache_bytes"` // -1 when Docker can't say
	// ImagesTotal and BuildCacheTotal are what all of Docker's images and
	// its whole build cache take up; -1 when Docker can't say.
	ImagesTotal     int64    `json:"images_total"`
	BuildCacheTotal int64    `json:"build_cache_total"`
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

// Plan lists what a pass would remove now, removing nothing. Image bytes
// are each image's own layers (not those it shares with another image), so
// a pass frees at least that much.
func (c *Collector) Plan(ctx context.Context) (Plan, error) {
	p := Plan{BuildCacheBytes: -1, ImagesTotal: -1, BuildCacheTotal: -1, VolumesEnabled: c.cfg.Volumes.Enabled}
	cands, err := c.candidates(ctx)
	if err != nil {
		return p, err
	}
	for _, cand := range cands {
		p.Images++
		p.ImageBytes += cand.size
		p.ImageRefs = append(p.ImageRefs, cand.refs...)
	}
	if du, ok := c.cfg.Docker.(diskUsager); ok {
		if u, err := du.DiskUsage(ctx, types.DiskUsageOptions{Types: []types.DiskUsageObject{types.ImageObject, types.BuildCacheObject}}); err == nil {
			p.ImagesTotal, p.BuildCacheTotal = u.LayersSize, cacheTotal(u.BuildCache)
			if c.cfg.UnusedFor > 0 {
				p.BuildCacheBytes = prunableCache(u.BuildCache, c.cfg.Now().Add(-c.cfg.UnusedFor))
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

// cacheTotal is the build cache's own size: records shared with images are
// counted with the images.
func cacheTotal(recs []*build.CacheRecord) int64 {
	var n int64
	for _, r := range recs {
		if r != nil && !r.Shared {
			n += r.Size
		}
	}
	return n
}

// prunableCache is the build cache a prune of records unused since cutoff
// frees: unused, unshared records last used before cutoff, less those that
// are parents of a record that stays. BuildKit keeps a kept record's parent
// chain, so an old base layer under a recent build frees nothing.
func prunableCache(recs []*build.CacheRecord, cutoff time.Time) int64 {
	byID := make(map[string]*build.CacheRecord, len(recs))
	for _, r := range recs {
		if r != nil && r.ID != "" {
			byID[r.ID] = r
		}
	}
	old := func(r *build.CacheRecord) bool {
		last := r.CreatedAt
		if r.LastUsedAt != nil {
			last = *r.LastUsedAt
		}
		return !r.InUse && !r.Shared && last.Before(cutoff)
	}
	held := map[string]bool{}
	var hold func(id string)
	hold = func(id string) {
		r := byID[id]
		if r == nil || held[id] {
			return
		}
		held[id] = true
		for _, p := range r.Parents {
			hold(p)
		}
	}
	for _, r := range recs {
		if r != nil && !old(r) {
			for _, p := range r.Parents {
				hold(p)
			}
		}
	}
	var n int64
	for _, r := range recs {
		if r != nil && old(r) && (r.ID == "" || !held[r.ID]) {
			n += r.Size
		}
	}
	return n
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
