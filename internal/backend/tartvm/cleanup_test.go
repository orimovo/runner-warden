package tartvm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// deleteMac also answers tart delete, and drops the VM from tart list.
type deleteMac struct {
	*diskMac
	deleted []string
}

func (f *deleteMac) Command(ctx context.Context, cmd, stdin string) (string, string, int, error) {
	if _, name, ok := strings.Cut(cmd, " delete '"); ok {
		name = strings.TrimSuffix(name, "'")
		f.deleted = append(f.deleted, name)
		f.tart = strings.Replace(f.tart, `"Name":"`+name+`"`, `"Name":"gone-`+name+`"`, 1)
		return "", "", 0, nil
	}
	return f.diskMac.Command(ctx, cmd, stdin)
}

func TestCleanupPlanAndTypedDelete(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	dm := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tart: `[{"Source":"local","Name":"runner-xcode","Size":60,"Running":true,"State":"running"},
			{"Source":"local","Name":"runner-base","Size":48,"Running":false,"State":"stopped"},
			{"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-base:latest","Size":22,"Running":false,"State":"stopped"}]`}
	h := newDiskHost(t, dm, now, DiskPolicy{ToolCacheMax: 20 * gb, ToolCacheTarget: 8 * gb})
	f := &deleteMac{diskMac: dm}
	h.cfg.Cmd = f
	ctx := context.Background()
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}

	p := h.CleanupPlan(ctx)
	if p.Error != "" || p.Kind != "mac" || p.Free != 100*gb {
		t.Fatalf("plan: %+v", p)
	}
	var ids []string
	for _, it := range p.Items {
		ids = append(ids, it.ID+"="+it.Class)
	}
	want := "caches=auto vm:runner-base=confirm vm:ghcr.io/cirruslabs/macos-tahoe-base:latest=confirm"
	if strings.Join(ids, " ") != want {
		t.Fatalf("items %v, want %s", ids, want)
	}
	if len(f.deleted) != 0 {
		t.Fatal("a plan must delete nothing")
	}

	// Picked but not named: kept.
	r := h.CleanupRun(ctx, []string{"vm:runner-base"}, nil, 0)
	if len(f.deleted) != 0 || len(r.Kept) != 1 || len(r.Done) != 0 {
		t.Fatalf("unnamed VM must be kept: %+v deleted=%v", r, f.deleted)
	}
	// A name that is not an unused VM, or not a tart name: refused.
	r = h.CleanupRun(ctx, []string{"vm:runner-xcode", "vm:x;rm -rf /"}, []string{"runner-xcode", "x;rm -rf /"}, 0)
	if len(f.deleted) != 0 || len(r.Kept) != 2 {
		t.Fatalf("must refuse: %+v deleted=%v", r, f.deleted)
	}
	// Named: deleted, once.
	r = h.CleanupRun(ctx, []string{"vm:runner-base"}, []string{"runner-base"}, 0)
	if r.Error != "" || len(f.deleted) != 1 || f.deleted[0] != "runner-base" || len(r.Done) != 1 {
		t.Fatalf("named VM: %+v deleted=%v", r, f.deleted)
	}
	for _, v := range h.Disk().Unused {
		if v.Name == "runner-base" {
			t.Fatal("deleted VM still listed")
		}
	}

	// While a job runs the plan still answers, from the last check.
	_ = h.Adopt(ctx, core.Handle{RunnerName: runner})
	p = h.CleanupPlan(ctx)
	if p.Error != "" || !strings.Contains(p.Note, "a job is running") {
		t.Fatalf("busy plan: %+v", p)
	}
}

// The plan sizes the guest's caches with du instead of leaving them
// unknown, says where each item is, and reports what runner-warden keeps
// on the Mac by kind, counting what is inside the VM once.
func TestCleanupPlanMeasuresGuestCachesAndUsage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	dm := &diskMac{fakeMac: fakeMac{guestAt: now, version: "2.400.0"}, guestKB: 50 * gb / 1024, hostKB: 100 * gb / 1024,
		tools: toolLine("flutter/3.24.0-stable", 4, now.Add(-time.Hour), now.Add(-time.Hour)),
		caches: "cache\tLibrary/Developer/Xcode/DerivedData\t" + fmt.Sprint(3*gb/1024) + "\n" +
			"cache\tLibrary/Caches/Homebrew\t" + fmt.Sprint(1*gb/1024) + "\n",
		tart: `[{"Source":"local","Name":"vm1","Size":60,"Running":true,"State":"running"},
			{"Source":"local","Name":"runner-base","Size":36,"Running":false,"State":"stopped"},
			{"Source":"OCI","Name":"ghcr.io/cirruslabs/macos-tahoe-base:latest","Size":32,"Running":false,"State":"stopped"}]`}
	h := newDiskHost(t, dm, now, DiskPolicy{})
	ctx := context.Background()
	if err := h.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	p := h.CleanupPlan(ctx)
	if p.Error != "" {
		t.Fatal(p.Error)
	}
	if p.Items[0].ID != "caches" || p.Items[0].Bytes != 4*gb {
		t.Fatalf("caches item must be measured: %+v", p.Items[0])
	}
	for _, it := range p.Items {
		if it.Bytes < 0 || it.Detail == "" {
			t.Fatalf("item %s: bytes %d, detail %q", it.ID, it.Bytes, it.Detail)
		}
	}
	kinds := map[string]int64{}
	unused := 0
	for _, u := range p.Usage {
		kinds[u.Kind] += u.Bytes
		if u.Unused {
			unused++
		}
	}
	want := map[string]int64{core.UseTartVM: 96e9, core.UseTartImage: 32e9, core.UseToolCache: 4 * gb, core.UseGuestCaches: 4 * gb}
	for k, b := range want {
		if kinds[k] != b {
			t.Fatalf("usage %s = %d, want %d (%+v)", k, kinds[k], b, p.Usage)
		}
	}
	if unused != 2 {
		t.Fatalf("runner-base and the image are unused: %+v", p.Usage)
	}
	// The tool cache and guest caches are inside runner-xcode's disk.
	if p.Used != 128e9 || p.Used != core.UsedBytes(p.Usage) {
		t.Fatalf("used %d", p.Used)
	}
}

func TestParseGuestCaches(t *testing.T) {
	c, a := parseGuestCaches("cache\tA\t2\ncache\tB\t3\nabandoned\tr1\t4\njunk\ncache\tC\tx\n")
	if c != 5*1024 || a != 4*1024 {
		t.Fatalf("got %d %d", c, a)
	}
}
