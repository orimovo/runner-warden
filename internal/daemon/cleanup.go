package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/backend/hostpool"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/hookapi"
	"github.com/orimovo/runner-warden/internal/imagegc"
)

// DiskGC is this host's image GC, as cleanup needs it.
type DiskGC interface {
	Plan(ctx context.Context) (imagegc.Plan, error)
	RunWith(ctx context.Context, o imagegc.RunOptions) (imagegc.Result, error)
	DiskFree(ctx context.Context) (free, size int64)
}

// macPlanner is a [[macos.host]] that plans and runs cleanup.
type macPlanner interface {
	CleanupPlan(ctx context.Context) core.CleanupHost
	CleanupRun(ctx context.Context, ids, del []string, wait time.Duration) core.CleanupHost
}

// linuxPlanner is a [[linux.host]] that plans and runs cleanup.
type linuxPlanner interface {
	CleanupPlan(ctx context.Context, unusedFor time.Duration) core.CleanupHost
	CleanupRun(ctx context.Context, ids []string, unusedFor time.Duration) core.CleanupHost
}

// cleanup serves `runner-warden cleanup`: a dry run lists every host's
// items; a run carries out the picked ones. Hosts are planned and run one
// after another, in a fixed order: this host, linked Linux hosts, Macs,
// Windows.
func (d *Daemon) cleanup(ctx context.Context, req hookapi.CleanupRequest) hookapi.CleanupResponse {
	picked := map[string][]string{}
	for _, it := range req.Items {
		h, id, ok := strings.Cut(it, "/")
		if !ok {
			return hookapi.CleanupResponse{Error: fmt.Sprintf("item %q is not host/id", it)}
		}
		picked[h] = append(picked[h], id)
	}
	if !req.DryRun {
		end, err := d.ops.begin("cleanup")
		if err != nil {
			return hookapi.CleanupResponse{Error: err.Error()}
		}
		defer end()
		d.log.Info("cleanup requested", "items", req.Items, "delete", req.Delete)
	}
	wait := time.Duration(req.WaitSeconds) * time.Second
	unusedFor := d.cfg.ImageGC.UnusedFor.D()
	var out []core.CleanupHost
	want := func(h string) bool { return req.Host == "" || req.Host == h }
	run := func(h string) bool { return req.DryRun || len(picked[h]) > 0 }

	local := d.localHostName()
	if d.diskGC != nil {
		if gc := d.diskGC(); gc != nil && want(local) && run(local) {
			if req.DryRun {
				out = append(out, d.localPlan(ctx, gc, local, unusedFor))
			} else {
				out = append(out, d.localRun(ctx, gc, local, picked[local]))
			}
		}
	}
	if p, ok := d.backends[core.Linux].(*hostpool.Pool); ok {
		for _, n := range p.Hosts() {
			lp, ok := p.Member(n).(linuxPlanner)
			if !ok || !want(n) || !run(n) {
				continue
			}
			if req.DryRun {
				out = append(out, lp.CleanupPlan(ctx, unusedFor))
			} else {
				out = append(out, lp.CleanupRun(ctx, picked[n], unusedFor))
			}
		}
	}
	if p, ok := d.backends[core.MacOS].(*hostpool.Pool); ok {
		for _, n := range p.Hosts() {
			mp, ok := p.Member(n).(macPlanner)
			if !ok || !want(n) || !run(n) {
				continue
			}
			if req.DryRun {
				out = append(out, mp.CleanupPlan(ctx))
			} else {
				out = append(out, mp.CleanupRun(ctx, picked[n], req.Delete, wait))
			}
		}
	}
	if req.DryRun && d.cfg.Windows.Enabled {
		var wins []string
		for _, v := range d.cfg.Windows.VMs {
			wins = append(wins, v.Name)
		}
		for _, h := range d.cfg.Windows.Hosts {
			wins = append(wins, h.Name)
		}
		for _, vm := range wins {
			if want(vm) {
				out = append(out, core.CleanupHost{Host: vm, Kind: "windows", Free: -1, DryRun: true,
					Note: "nothing to clean: each job's folder and temp files are removed when the job ends"})
			}
		}
	}
	if req.Host != "" && len(out) == 0 {
		return hookapi.CleanupResponse{Error: fmt.Sprintf("no host %q with anything to clean", req.Host)}
	}
	return hookapi.CleanupResponse{Hosts: out}
}

func (d *Daemon) localHostName() string {
	if d.cfg.Instance != "" {
		return d.cfg.Instance
	}
	return "this host"
}

func (d *Daemon) localPlan(ctx context.Context, gc DiskGC, name string, unusedFor time.Duration) core.CleanupHost {
	ch := core.CleanupHost{Host: name, Kind: "linux", DryRun: true}
	ch.Free, ch.Size = gc.DiskFree(ctx)
	p, err := gc.Plan(ctx)
	if err != nil {
		ch.Error = err.Error()
		return ch
	}
	ch.Items = append(ch.Items,
		core.CleanupItem{ID: "images", Label: fmt.Sprintf("unused Docker images (%d, untouched for %s)", p.Images, core.AgeText(unusedFor)), Bytes: p.ImageBytes, Class: core.CleanAuto},
		core.CleanupItem{ID: "build-cache", Label: "Docker build cache untouched for " + core.AgeText(unusedFor), Bytes: p.BuildCacheBytes, Class: core.CleanAuto})
	if p.VolumesEnabled && len(p.Volumes) > 0 {
		ch.Items = append(ch.Items, core.CleanupItem{ID: "volumes", Label: fmt.Sprintf("unused Docker volumes (%d, by volume_gc's keep rules)", len(p.Volumes)), Bytes: -1, Class: core.CleanReview})
	}
	return ch
}

func (d *Daemon) localRun(ctx context.Context, gc DiskGC, name string, ids []string) core.CleanupHost {
	ch := core.CleanupHost{Host: name, Kind: "linux"}
	before, _ := gc.DiskFree(ctx)
	o := imagegc.RunOptions{Images: slices.Contains(ids, "images"), BuildCache: slices.Contains(ids, "build-cache"), Volumes: slices.Contains(ids, "volumes")}
	r, err := gc.RunWith(ctx, o)
	if err != nil {
		ch.Error = err.Error()
		return ch
	}
	for _, id := range []string{"images", "build-cache", "volumes"} {
		if slices.Contains(ids, id) {
			ch.Done = append(ch.Done, id)
		}
	}
	if r.AbortedPulls || r.DrainTimedOut {
		ch.Kept = append(ch.Kept, "some images: a pull was in flight, so the pass stopped early")
	}
	if r.VolumesFailed > 0 {
		ch.Kept = append(ch.Kept, fmt.Sprintf("%d volumes: Docker refused (in use)", r.VolumesFailed))
	}
	ch.Free, ch.Size = gc.DiskFree(ctx)
	if before >= 0 && ch.Free > before {
		ch.Freed = ch.Free - before
	}
	return ch
}
