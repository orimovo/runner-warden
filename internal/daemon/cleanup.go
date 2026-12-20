package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/backend/hostpool"
	"github.com/orimovo/runner-warden/internal/backend/linuxhost"
	"github.com/orimovo/runner-warden/internal/backend/winvm"
	"github.com/orimovo/runner-warden/internal/config"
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
		for _, v := range d.cfg.Windows.Members() {
			if want(v.Name) {
				out = append(out, d.windowsPlan(ctx, v, local))
			}
		}
	}
	if req.DryRun {
		out = d.withUsage(out)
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
	ch.Items = linuxhost.DockerItems(p.Images, p.ImageBytes, p.BuildCacheBytes, unusedFor, name)
	if p.VolumesEnabled && len(p.Volumes) > 0 {
		ch.Items = append(ch.Items, core.CleanupItem{ID: "volumes", Label: fmt.Sprintf("unused Docker volumes (%d, by volume_gc's keep rules)", len(p.Volumes)), Bytes: -1, Class: core.CleanReview,
			Detail: "In Docker's storage on " + name + ". No container uses them, but they may hold data someone still wants: deleting them loses it for good."})
	}
	ch.Usage = linuxhost.DockerUsage(p.ImagesTotal, p.BuildCacheTotal, name)
	for _, v := range d.cfg.Windows.VMs {
		if d.cfg.Windows.Enabled && v.StorageDir != "" {
			ch.Usage = append(ch.Usage, core.StorageUse{Kind: core.UseWindowsVM, Label: "Windows VM " + v.Name + " disk (" + v.StorageDir + ")", Bytes: allocated(v.StorageDir)})
		}
	}
	return ch
}

// windowsDiskUser measures a Windows member's work folders.
type windowsDiskUser interface {
	DiskUse(ctx context.Context, vm string) (winvm.DiskUse, error)
}

// windowsPlan is a Windows member's plan: nothing to clean (each job's
// folder goes when the job ends), and what its work folders hold.
func (d *Daemon) windowsPlan(ctx context.Context, v config.WindowsVM, local string) core.CleanupHost {
	ch := core.CleanupHost{Host: v.Name, Kind: "windows", Free: -1, DryRun: true,
		Note: "nothing to clean: each job's folder and temp files are removed when the job ends"}
	if !v.IsRemote() {
		ch.Inside = local
	}
	wu, ok := d.win.(windowsDiskUser)
	if !ok {
		return ch
	}
	u, err := wu.DiskUse(ctx, v.Name)
	if err != nil {
		ch.Note += "; work folders are measured once it is up"
		return ch
	}
	ch.Free, ch.Size = u.Free, u.Size
	if u.Work >= 0 {
		ch.Usage = []core.StorageUse{{Kind: core.UseWindowsWork, Label: "job work folders (" + d.cfg.Windows.WorkDir + " on " + v.Name + ")", Bytes: u.Work}}
	}
	return ch
}

// withUsage completes a plan's storage figures: each Linux machine's
// automatic caches, a tart VM or image listed once per Mac (hosts on one
// Mac see the same ones), and each host's total.
func (d *Daemon) withUsage(out []core.CleanupHost) []core.CleanupHost {
	d.mu.Lock()
	caches := slices.Clone(d.caches)
	d.mu.Unlock()
	seen := map[string]bool{}
	for i := range out {
		h := &out[i]
		switch h.Kind {
		case "linux", "linux-host":
			machine := ""
			if h.Kind == "linux-host" {
				machine = h.Host
			}
			if u, ok := autoCacheUse(caches, machine, h.Host); ok {
				h.Usage = append(h.Usage, u)
			}
		case "mac":
			if h.Machine != "" && seen[h.Machine] {
				h.Usage = slices.DeleteFunc(h.Usage, func(u core.StorageUse) bool { return u.Unused })
				h.Items = slices.DeleteFunc(h.Items, func(it core.CleanupItem) bool { return strings.HasPrefix(it.ID, "vm:") })
			}
			if h.Machine != "" {
				seen[h.Machine] = true
			}
		}
		h.Used = core.UsedBytes(h.Usage)
	}
	return out
}

// autoCacheUse sums one machine's automatic caches ("" is this host).
func autoCacheUse(caches []autocache.Usage, machine, name string) (core.StorageUse, bool) {
	var n int64
	found := false
	for _, c := range caches {
		if c.Machine == machine {
			n += c.Bytes
			found = true
		}
	}
	if !found {
		return core.StorageUse{}, false
	}
	return core.StorageUse{Kind: core.UseAutoCache, Label: "automatic caches: tool and package caches jobs share (auto_cache, on " + name + ")", Bytes: n}, true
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
