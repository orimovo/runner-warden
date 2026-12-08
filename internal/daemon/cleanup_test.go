package daemon

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/hookapi"
	"github.com/orimovo/runner-warden/internal/imagegc"
)

type fakeGC struct {
	ran  []imagegc.RunOptions
	free int64
}

func (f *fakeGC) Plan(context.Context) (imagegc.Plan, error) {
	return imagegc.Plan{Images: 3, ImageBytes: 300, BuildCacheBytes: 40, VolumesEnabled: true, Volumes: []string{"v1"}}, nil
}

func (f *fakeGC) RunWith(_ context.Context, o imagegc.RunOptions) (imagegc.Result, error) {
	f.ran = append(f.ran, o)
	f.free += 340
	return imagegc.Result{}, nil
}

func (f *fakeGC) DiskFree(context.Context) (int64, int64) { return f.free, 1000 }

func TestCleanupPlansAndRunsThisHost(t *testing.T) {
	gc := &fakeGC{free: 100}
	cfg := &config.Config{Instance: "home-ci"}
	cfg.Windows.Enabled = true
	cfg.Windows.VMs = []config.WindowsVM{{Name: "win-1"}}
	d := &Daemon{cfg: cfg, log: slog.New(slog.DiscardHandler), diskGC: func() DiskGC { return gc }}
	ctx := context.Background()

	plan := d.cleanup(ctx, hookapi.CleanupRequest{DryRun: true})
	if plan.Error != "" || len(plan.Hosts) != 2 {
		t.Fatalf("%+v", plan)
	}
	h := plan.Hosts[0]
	var ids []string
	for _, it := range h.Items {
		ids = append(ids, it.ID+"="+it.Class)
	}
	if h.Host != "home-ci" || h.Free != 100 || strings.Join(ids, " ") != "images=auto build-cache=auto volumes=review" {
		t.Fatalf("local plan %+v", h)
	}
	if w := plan.Hosts[1]; w.Host != "win-1" || w.Kind != "windows" || len(w.Items) != 0 {
		t.Fatalf("windows %+v", w)
	}
	if len(gc.ran) != 0 {
		t.Fatal("a plan must run nothing")
	}

	res := d.cleanup(ctx, hookapi.CleanupRequest{Items: []string{"home-ci/images"}})
	if res.Error != "" || len(res.Hosts) != 1 || res.Hosts[0].Freed != 340 || len(gc.ran) != 1 || !gc.ran[0].Images || gc.ran[0].BuildCache || gc.ran[0].Volumes {
		t.Fatalf("run %+v ran %+v", res, gc.ran)
	}
	if r := d.cleanup(ctx, hookapi.CleanupRequest{Items: []string{"no-slash"}}); r.Error == "" {
		t.Fatal("bad item accepted")
	}
	if r := d.cleanup(ctx, hookapi.CleanupRequest{Host: "nope", DryRun: true}); r.Error == "" {
		t.Fatal("unknown host accepted")
	}
}
