package linuxhost

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// CleanupPlan lists what `runner-warden cleanup` could remove from this
// host's Docker: unused images and old build cache, as the automatic pass
// on the daemon's own host would.
func (h *Host) CleanupPlan(ctx context.Context, unusedFor time.Duration) core.CleanupHost {
	ch := core.CleanupHost{Host: h.cfg.Name, Kind: "linux-host", Free: -1, DryRun: true}
	if !h.Up() {
		ch.Error = "host is unreachable"
		return ch
	}
	resp, err := h.call(ctx, Request{Op: OpDiskGC, GC: &DiskGC{DryRun: true, Images: true, BuildCache: true, UnusedFor: unusedFor}})
	if err != nil || resp.GC == nil {
		ch.Error = errText(err, "the agent did not answer the plan (update it: it updates itself at the next probe)")
		return ch
	}
	g := resp.GC
	ch.Free, ch.Size, ch.Note = g.Free, g.Size, g.Note
	ch.Items = DockerItems(g.Images, g.ImageBytes, g.BuildCacheBytes, unusedFor, h.cfg.Name)
	if g.Totals {
		ch.Usage = DockerUsage(g.ImagesTotal, g.BuildCacheTotal, h.cfg.Name)
	}
	ch.Used = core.UsedBytes(ch.Usage)
	return ch
}

// CleanupRun removes the picked parts on the host.
func (h *Host) CleanupRun(ctx context.Context, ids []string, unusedFor time.Duration) core.CleanupHost {
	ch := core.CleanupHost{Host: h.cfg.Name, Kind: "linux-host", Free: -1}
	req := &DiskGC{Images: slices.Contains(ids, "images"), BuildCache: slices.Contains(ids, "build-cache"), UnusedFor: unusedFor}
	if !req.Images && !req.BuildCache {
		return ch
	}
	before, _ := h.call(ctx, Request{Op: OpDiskGC, GC: &DiskGC{DryRun: true, UnusedFor: unusedFor}})
	what := ""
	if req.Images {
		what += " images"
	}
	if req.BuildCache {
		what += " build-cache"
	}
	core.CmdLog(ctx, "ssh %s runner-warden agent diskgc%s", h.cfg.Name, what)
	resp, err := h.call(ctx, Request{Op: OpDiskGC, GC: req})
	if resp.GC != nil {
		// The host's own commands, as it ran them (its output lines are
		// already indented).
		for _, l := range resp.GC.Log {
			core.CmdLog(ctx, "%s", l)
		}
	}
	if err != nil || resp.GC == nil {
		ch.Error = errText(err, "the agent did not answer")
		return ch
	}
	g := resp.GC
	ch.Free, ch.Size, ch.Note = g.Free, g.Size, g.Note
	if req.Images {
		ch.Done = append(ch.Done, "images")
	}
	if req.BuildCache {
		ch.Done = append(ch.Done, "build-cache")
	}
	if before.GC != nil && before.GC.Free >= 0 && g.Free > before.GC.Free {
		ch.Freed = g.Free - before.GC.Free
	}
	return ch
}

// DockerItems are the cleanup items of a Linux machine's Docker, with what
// deleting each does.
func DockerItems(images int, imageBytes, cacheBytes int64, unusedFor time.Duration, machine string) []core.CleanupItem {
	age := core.AgeText(unusedFor)
	return []core.CleanupItem{
		{ID: "images", Label: fmt.Sprintf("unused Docker images (%d, untouched for %s)", images, age), Bytes: imageBytes, Class: core.CleanAuto,
			Detail: "In Docker's storage on " + machine + ". No container uses them. Deleting them frees the space; a job that needs one pulls or builds it again."},
		{ID: "build-cache", Label: "Docker build cache untouched for " + age, Bytes: cacheBytes, Class: core.CleanAuto,
			Detail: "In Docker's storage on " + machine + ". Deleting it frees the space; the next image build redoes those steps."},
	}
}

// DockerUsage is what Docker keeps on a Linux machine, as far as known.
func DockerUsage(images, cache int64, machine string) []core.StorageUse {
	var us []core.StorageUse
	if images >= 0 {
		us = append(us, core.StorageUse{Kind: core.UseDockerImages, Label: "Docker images (Docker's storage on " + machine + ")", Bytes: images})
	}
	if cache >= 0 {
		us = append(us, core.StorageUse{Kind: core.UseBuildCache, Label: "Docker build cache (Docker's storage on " + machine + ")", Bytes: cache})
	}
	return us
}

func errText(err error, otherwise string) string {
	if err != nil {
		return err.Error()
	}
	return otherwise
}
