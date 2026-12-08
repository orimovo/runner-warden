package main

import (
	"testing"

	"github.com/orimovo/runner-warden/internal/core"
)

func TestCleanupRowsDefaults(t *testing.T) {
	hosts := []core.CleanupHost{
		{Host: "home-ci", Kind: "linux", Free: -1, Items: []core.CleanupItem{
			{ID: "images", Class: core.CleanAuto, Bytes: 10},
			{ID: "volumes", Class: core.CleanReview, Bytes: -1},
		}},
		{Host: "kyle-mac", Kind: "mac", Free: -1, Items: []core.CleanupItem{
			{ID: "vm:runner-base", Class: core.CleanConfirm, Name: "runner-base"},
			{ID: "vm:other", Class: core.CleanConfirm, Name: "other"},
		}},
	}
	rows, refs := cleanupRows(hosts, []string{"home-ci/volumes"}, []string{"runner-base"})
	if len(rows) != len(refs) || len(rows) != 6 {
		t.Fatalf("%d rows, %d refs", len(rows), len(refs))
	}
	want := []bool{false, true, true, false, true, false}
	for i, r := range rows {
		if r.Checked != want[i] {
			t.Errorf("row %d (%s) checked=%v", i, r.Label, r.Checked)
		}
	}
	if !rows[0].Header || !rows[3].Header {
		t.Error("hosts are headers")
	}
	// Without an include, review items start unticked.
	rows, _ = cleanupRows(hosts, nil, nil)
	if rows[2].Checked || rows[4].Checked {
		t.Error("review and confirm items must start unticked")
	}
}
