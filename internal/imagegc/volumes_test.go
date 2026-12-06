package imagegc

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"

	"github.com/orimovo/runner-warden/internal/naming"
)

func vol(name string, age time.Duration) *volume.Volume {
	return &volume.Volume{Name: name, Driver: "local", CreatedAt: now.Add(-age).Format(time.RFC3339)}
}

func mounting(names ...string) container.Summary {
	var c container.Summary
	for _, n := range names {
		c.Mounts = append(c.Mounts, container.MountPoint{Type: mount.TypeVolume, Name: n})
	}
	return c
}

func runnerStarted(age time.Duration) container.Summary {
	return container.Summary{
		Created: now.Add(-age).Unix(),
		Labels:  map[string]string{naming.MetaManaged: "1", naming.MetaRole: roleRunner},
	}
}

func volumesOn(c *Config) {
	c.Volumes = VolumeConfig{Enabled: true, MinAge: 24 * time.Hour}
}

func sorted(xs []string) []string {
	out := slices.Clone(xs)
	slices.Sort(out)
	return out
}

func TestVolumesLeftAloneUnlessEnabled(t *testing.T) {
	d := &fakeDocker{vols: []*volume.Volume{vol("old", 48*time.Hour)}}
	c := newGC(t, d, nil, nil)
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.volListOpts) != 0 || len(d.volRemoved) != 0 || len(res.Volumes) != 0 {
		t.Fatalf("volumes touched while disabled: listed %d removed %v", len(d.volListOpts), d.volRemoved)
	}
}

func TestVolumesRemovedOnlyWhenUnusedOldAndNotKept(t *testing.T) {
	withOpts := vol("nfs-share", 48*time.Hour)
	withOpts.Options = map[string]string{"type": "nfs"}
	otherDriver := vol("remote", 48*time.Hour)
	otherDriver.Driver = "rclone"
	noDate := vol("no-date", 48*time.Hour)
	noDate.CreatedAt = ""
	d := &fakeDocker{
		conts: []container.Summary{mounting("attached-stopped")},
		vols: []*volume.Volume{
			vol("buildx_buildkit_builder-10_state", 48*time.Hour),
			vol("0123abcd", 72*time.Hour),
			vol("fresh", time.Hour),
			vol("attached-stopped", 48*time.Hour),
			vol("my-cache-gomod", 48*time.Hour),
			vol("app-data", 48*time.Hour),
			withOpts, otherDriver, noDate, nil,
		},
	}
	c := newGC(t, d, nil, func(c *Config) {
		volumesOn(c)
		c.Volumes.Keep = []string{"my-cache-*", "app-data"}
	})
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0123abcd", "buildx_buildkit_builder-10_state"}
	if got := sorted(d.volRemoved); !slices.Equal(got, want) {
		t.Errorf("removed %v, want %v", got, want)
	}
	if got := sorted(res.Volumes); !slices.Equal(got, want) {
		t.Errorf("result volumes %v, want %v", got, want)
	}
	if len(d.volListOpts) != 1 || !d.volListOpts[0].Filters.ExactMatch("dangling", "true") {
		t.Errorf("volumes must be listed once with dangling=true: %+v", d.volListOpts)
	}
}

// A job in flight may have created a volume and removed its container again
// (or not created it yet): nothing newer than the oldest runner goes, however
// short min_age is.
func TestVolumesNewerThanTheOldestRunnerStay(t *testing.T) {
	d := &fakeDocker{
		conts: []container.Summary{runnerStarted(2 * time.Hour), runnerStarted(5 * time.Hour)},
		vols: []*volume.Volume{
			vol("before-any-runner", 6*time.Hour),
			vol("during-oldest-job", 4*time.Hour),
			vol("during-newest-job", time.Hour),
		},
	}
	c := newGC(t, d, nil, func(c *Config) {
		volumesOn(c)
		c.Volumes.MinAge = 30 * time.Minute
	})
	if _, err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.volRemoved, []string{"before-any-runner"}) {
		t.Fatalf("removed %v", d.volRemoved)
	}
}

// Containers that are not runners (a long-lived VM, a foreign stack) do not
// push the cutoff back.
func TestOnlyRunnerContainersHoldVolumesBack(t *testing.T) {
	vm := runnerStarted(240 * time.Hour)
	vm.Labels[naming.MetaRole] = "vm"
	foreign := container.Summary{Created: now.Add(-240 * time.Hour).Unix()}
	d := &fakeDocker{
		conts: []container.Summary{vm, foreign},
		vols:  []*volume.Volume{vol("old", 48*time.Hour)},
	}
	c := newGC(t, d, nil, volumesOn)
	if _, err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.volRemoved, []string{"old"}) {
		t.Fatalf("removed %v", d.volRemoved)
	}
}

func TestVolumeDryRunRemovesNothing(t *testing.T) {
	d := &fakeDocker{vols: []*volume.Volume{vol("old", 48*time.Hour), vol("fresh", time.Hour)}}
	c := newGC(t, d, nil, func(c *Config) {
		volumesOn(c)
		c.Volumes.DryRun = true
	})
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.volRemoved) != 0 {
		t.Fatalf("dry run removed %v", d.volRemoved)
	}
	if !slices.Equal(res.Volumes, []string{"old"}) {
		t.Fatalf("dry run should report what would go: %v", res.Volumes)
	}
}

func TestVolumeRefusedByDockerIsToleratedAndCounted(t *testing.T) {
	d := &fakeDocker{
		vols:          []*volume.Volume{vol("taken", 48*time.Hour), vol("free", 48*time.Hour)},
		volRemoveFail: map[string]bool{"taken": true},
	}
	c := newGC(t, d, nil, volumesOn)
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.volRemoved, []string{"free"}) || !slices.Equal(res.Volumes, []string{"free"}) || res.VolumesFailed != 1 {
		t.Fatalf("removed %v result %+v", d.volRemoved, res)
	}
}

// Volumes hold no image content, so a pull that never ends stops the image
// step but not the volume step, and volumes go before pulls are held.
func TestVolumesDoNotWaitForPulls(t *testing.T) {
	d := &fakeDocker{
		imgs:    []image.Summary{{ID: "a", RepoTags: []string{"a:1"}}},
		tagTime: map[string]time.Time{"a": now.Add(-48 * time.Hour)},
		vols:    []*volume.Volume{vol("old", 48*time.Hour)},
	}
	g := &fakeGate{inflight: 1}
	c := newGC(t, d, []PullGate{g}, volumesOn)
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.DrainTimedOut || len(d.removed) != 0 {
		t.Fatalf("image step must still skip: %+v removed %v", res, d.removed)
	}
	if !slices.Equal(d.volRemoved, []string{"old"}) {
		t.Fatalf("volumes removed %v", d.volRemoved)
	}
}

func TestLastPassSurvivesRestart(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "imagegc.last")
	withStamp := func(c *Config) { c.Stamp = stamp }
	first := newGC(t, &fakeDocker{}, nil, withStamp)
	if got := first.lastPass(); !got.Equal(now) {
		t.Fatalf("no stamp: clock should start now, got %v", got)
	}
	ran := now.Add(-21 * time.Hour)
	first.markPass(ran)

	restarted := newGC(t, &fakeDocker{}, nil, func(c *Config) {
		withStamp(c)
		c.DiskUsedPercent = func(string) (int, error) { return 10, nil }
	})
	last := restarted.lastPass()
	if !last.Equal(ran) {
		t.Fatalf("last pass after restart = %v, want %v", last, ran)
	}
	if restarted.due(context.Background(), last) == "" {
		t.Error("a pass overdue before the restart should be due after it")
	}
}

func TestLastPassIgnoresUnusableStamp(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "imagegc.last")
	for name, content := range map[string]string{
		"garbage": "not a time",
		"future":  now.Add(time.Hour).Format(time.RFC3339),
	} {
		if err := os.WriteFile(stamp, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newGC(t, &fakeDocker{}, nil, func(c *Config) { c.Stamp = stamp })
		if got := c.lastPass(); !got.Equal(now) {
			t.Errorf("%s stamp: got %v, want now", name, got)
		}
	}
}
