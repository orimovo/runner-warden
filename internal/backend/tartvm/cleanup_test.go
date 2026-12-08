package tartvm

import (
	"context"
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
