package daemon

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/backend/winvm"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hookapi"
	"github.com/orimovo/runner-warden/internal/imagegc"
)

type fakeGC struct {
	ran  []imagegc.RunOptions
	free int64
}

func (f *fakeGC) Plan(context.Context) (imagegc.Plan, error) {
	return imagegc.Plan{Images: 3, ImageBytes: 300, BuildCacheBytes: 40, ImagesTotal: 2000, BuildCacheTotal: 60, VolumesEnabled: true, Volumes: []string{"v1"}}, nil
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

// fakeWin answers DiskUse like a Windows pool.
type fakeWin struct {
	WindowsPool
	use map[string]winvm.DiskUse
}

func (f fakeWin) DiskUse(_ context.Context, vm string) (winvm.DiskUse, error) {
	u, ok := f.use[vm]
	if !ok {
		return winvm.DiskUse{Work: -1, Free: -1, Size: -1}, winvm.ErrDown
	}
	return u, nil
}

// A plan says what runner-warden keeps on each machine, by kind: Docker's
// totals and automatic caches here, a local Windows VM's disk here and its
// work folders inside it, and a Windows host's work folders on its own disk.
func TestCleanupPlanReportsStorageUse(t *testing.T) {
	gc := &fakeGC{free: 100}
	cfg := &config.Config{Instance: "home-ci"}
	cfg.Windows.Enabled = true
	cfg.Windows.WorkDir = `C:\rw`
	cfg.Windows.VMs = []config.WindowsVM{{Name: "win-1", StorageDir: t.TempDir()}}
	cfg.Windows.Hosts = []config.WindowsHost{{Name: "pc"}}
	d := &Daemon{cfg: cfg, log: slog.New(slog.DiscardHandler), diskGC: func() DiskGC { return gc },
		win:    fakeWin{use: map[string]winvm.DiskUse{"pc": {Work: 70, Free: 500, Size: 900}}},
		caches: []autocache.Usage{{Scope: "a", Bytes: 5}, {Scope: "b", Bytes: 6}, {Machine: "wsl", Scope: "a", Bytes: 99}}}
	plan := d.cleanup(context.Background(), hookapi.CleanupRequest{DryRun: true})
	if plan.Error != "" || len(plan.Hosts) != 3 {
		t.Fatalf("%+v", plan)
	}
	kinds := func(h core.CleanupHost) map[string]int64 {
		m := map[string]int64{}
		for _, u := range h.Usage {
			m[u.Kind] += u.Bytes
		}
		return m
	}
	local := kinds(plan.Hosts[0])
	if local[core.UseDockerImages] != 2000 || local[core.UseBuildCache] != 60 || local[core.UseAutoCache] != 11 {
		t.Fatalf("local usage %+v", plan.Hosts[0].Usage)
	}
	if _, ok := local[core.UseWindowsVM]; !ok {
		t.Fatalf("local Windows VM disk missing: %+v", plan.Hosts[0].Usage)
	}
	if plan.Hosts[0].Used != core.UsedBytes(plan.Hosts[0].Usage) {
		t.Fatal("used must total the usage")
	}
	for _, it := range plan.Hosts[0].Items {
		if it.Detail == "" {
			t.Fatalf("item %s says nothing about where it is", it.ID)
		}
	}
	vm := plan.Hosts[1]
	if vm.Host != "win-1" || vm.Inside != "home-ci" || len(vm.Usage) != 0 {
		t.Fatalf("local VM, never up: %+v", vm)
	}
	pc := plan.Hosts[2]
	if pc.Host != "pc" || pc.Inside != "" || pc.Free != 500 || pc.Size != 900 || kinds(pc)[core.UseWindowsWork] != 70 || pc.Used != 70 {
		t.Fatalf("windows host: %+v", pc)
	}
}

// Two hosts on one Mac see the same unused VMs: they are listed once.
func TestWithUsageListsAMacsUnusedVMsOnce(t *testing.T) {
	d := &Daemon{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	mac := func(host string) core.CleanupHost {
		return core.CleanupHost{Host: host, Kind: "mac", Machine: "mac-ci-1",
			Items: []core.CleanupItem{{ID: "caches"}, {ID: "vm:runner-base"}},
			Usage: []core.StorageUse{{Kind: core.UseTartVM, Bytes: 10}, {Kind: core.UseTartVM, Bytes: 36, Unused: true}}}
	}
	out := d.withUsage([]core.CleanupHost{mac("a"), mac("b")})
	if out[0].Used != 46 || len(out[0].Items) != 2 {
		t.Fatalf("first: %+v", out[0])
	}
	if out[1].Used != 10 || len(out[1].Items) != 1 {
		t.Fatalf("second: %+v", out[1])
	}
}
