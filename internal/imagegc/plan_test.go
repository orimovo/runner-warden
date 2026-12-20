package imagegc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"

	"github.com/orimovo/runner-warden/internal/core"
)

// sizedDocker also answers DiskUsage for the build cache.
type sizedDocker struct {
	*fakeDocker
	cache []*build.CacheRecord
}

func (s *sizedDocker) DiskUsage(context.Context, types.DiskUsageOptions) (types.DiskUsage, error) {
	return types.DiskUsage{BuildCache: s.cache, LayersSize: 1000}, nil
}

func TestPlanRemovesNothing(t *testing.T) {
	old := now.Add(-48 * time.Hour)
	recent := now.Add(-time.Hour)
	d := &fakeDocker{
		conts:   []container.Summary{{ImageID: "sha-used"}},
		imgs:    []image.Summary{{ID: "sha-used", RepoTags: []string{"used:1"}, Size: 7}, {ID: "sha-old", RepoTags: []string{"old:1"}, Size: 100}, {ID: "sha-old2", RepoTags: []string{"old:2"}, Size: 50}},
		tagTime: map[string]time.Time{"sha-used": old, "sha-old": old, "sha-old2": old},
	}
	s := &sizedDocker{fakeDocker: d, cache: []*build.CacheRecord{
		{Size: 10, LastUsedAt: &old}, {Size: 20, LastUsedAt: &recent}, {Size: 40, InUse: true, LastUsedAt: &old}, {Size: 80, CreatedAt: old},
		{Size: 500, Shared: true, LastUsedAt: &recent},
	}}
	c := newGC(t, s, nil, nil)
	p, err := c.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.Images != 2 || p.ImageBytes != 150 || p.BuildCacheBytes != 90 || p.VolumesEnabled {
		t.Fatalf("%+v", p)
	}
	// The totals are everything Docker holds; a shared record counts with
	// the images.
	if p.ImagesTotal != 1000 || p.BuildCacheTotal != 150 {
		t.Fatalf("totals: %+v", p)
	}
	if len(d.removed) != 0 || d.cachePrune != 0 {
		t.Fatal("a plan must remove nothing")
	}
	// Without DiskUsage the build cache size is unknown.
	if p, _ := newGC(t, d, nil, nil).Plan(context.Background()); p.BuildCacheBytes != -1 || p.ImagesTotal != -1 || p.BuildCacheTotal != -1 {
		t.Fatalf("%+v", p)
	}
}

func TestRunWithPicksParts(t *testing.T) {
	old := now.Add(-48 * time.Hour)
	d := &fakeDocker{imgs: []image.Summary{{ID: "sha-old", RepoTags: []string{"old:1"}, Size: 100}}, tagTime: map[string]time.Time{"sha-old": old}}
	c := newGC(t, d, []PullGate{&fakeGate{}}, nil)
	if _, err := c.RunWith(context.Background(), RunOptions{BuildCache: true}); err != nil {
		t.Fatal(err)
	}
	if len(d.removed) != 0 || d.cachePrune != 1 {
		t.Fatalf("build cache only: removed %v, prunes %d", d.removed, d.cachePrune)
	}
	if _, err := c.RunWith(context.Background(), RunOptions{Images: true}); err != nil {
		t.Fatal(err)
	}
	if len(d.removed) != 1 || d.cachePrune != 1 {
		t.Fatalf("images only: removed %v, prunes %d", d.removed, d.cachePrune)
	}
}

func TestRunReportsItsCommands(t *testing.T) {
	old := now.Add(-48 * time.Hour)
	d := &fakeDocker{imgs: []image.Summary{{ID: "sha-old", RepoTags: []string{"old:1"}, Size: 100}}, tagTime: map[string]time.Time{"sha-old": old}}
	c := newGC(t, d, []PullGate{&fakeGate{}}, nil)
	var lines []string
	ctx := core.WithCmdLog(context.Background(), func(l string) { lines = append(lines, l) })
	if _, err := c.RunWith(ctx, RunOptions{Images: true, BuildCache: true}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(lines, "\n")
	if !strings.Contains(got, "docker image rm old:1") || !strings.Contains(got, "docker builder prune --all --force --filter until=") {
		t.Fatalf("command log:\n%s", got)
	}
}

// A prune keeps the parent chain of every record that stays, so an old
// base layer under a recent build is not counted as freeable.
func TestPrunableCacheSkipsParentsOfKeptRecords(t *testing.T) {
	old := now.Add(-72 * time.Hour)
	recent := now.Add(-time.Hour)
	cutoff := now.Add(-24 * time.Hour)
	recs := []*build.CacheRecord{
		{ID: "base", Size: 1000, LastUsedAt: &old},
		{ID: "mid", Size: 200, LastUsedAt: &old, Parents: []string{"base"}},
		{ID: "top", Size: 30, LastUsedAt: &recent, Parents: []string{"mid"}}, // keeps mid and base
		{ID: "lone", Size: 7, LastUsedAt: &old},
		{ID: "leaf", Size: 5, LastUsedAt: &old, Parents: []string{"lone"}}, // whole chain old: both go
		{ID: "shared", Size: 9000, LastUsedAt: &old, Shared: true},
		{ID: "base2", Size: 400, CreatedAt: old},
		{ID: "merge", Size: 1, LastUsedAt: &recent, Parents: []string{"lone2", "base2"}}, // several parents: both kept
		{ID: "lone2", Size: 300, LastUsedAt: &old},
	}
	if got := prunableCache(recs, cutoff); got != 12 {
		t.Fatalf("prunable = %d, want 12 (lone + leaf)", got)
	}
}

func TestPlanCountsOnlyAnImagesOwnLayers(t *testing.T) {
	old := now.Add(-48 * time.Hour)
	d := &fakeDocker{
		imgs:    []image.Summary{{ID: "sha-a", RepoTags: []string{"a:1"}, Size: 100, SharedSize: 60}, {ID: "sha-b", RepoTags: []string{"b:1"}, Size: 50, SharedSize: -1}},
		tagTime: map[string]time.Time{"sha-a": old, "sha-b": old},
	}
	p, err := newGC(t, d, nil, nil).Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.Images != 2 || p.ImageBytes != 90 {
		t.Fatalf("plan: %+v, want 2 images, 90 bytes", p)
	}
}
