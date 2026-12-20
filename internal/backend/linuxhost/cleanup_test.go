package linuxhost

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

func TestDockerItemsAndUsage(t *testing.T) {
	items := DockerItems(2, 100, 40, 24*time.Hour, "wsl")
	if len(items) != 2 || items[0].ID != "images" || items[0].Bytes != 100 || items[1].Bytes != 40 {
		t.Fatalf("%+v", items)
	}
	for _, it := range items {
		if it.Class != core.CleanAuto || it.Detail == "" {
			t.Fatalf("%+v", it)
		}
	}
	us := DockerUsage(900, 30, "wsl")
	if len(us) != 2 || us[0].Kind != core.UseDockerImages || us[1].Kind != core.UseBuildCache || core.UsedBytes(us) != 930 {
		t.Fatalf("%+v", us)
	}
	// What Docker can't size is left out, not shown as unknown.
	if us := DockerUsage(-1, 30, "wsl"); len(us) != 1 || us[0].Kind != core.UseBuildCache {
		t.Fatalf("%+v", us)
	}
}
