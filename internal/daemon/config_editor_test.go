package daemon

import (
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
)

func TestConfigEditor(t *testing.T) {
	src := configsync.Source{Repo: "org/repo", Path: "host.toml", Ref: "main", TokenFile: "private"}
	st := configsync.Status{Repo: src.Repo, Path: src.Path, Ref: src.Ref, Result: configsync.ResultInSync, Commit: "abc"}
	limits := config.Limits{MemoryBudget: 2 << 30, DefaultJobMem: 512 << 20, Lanes: 2}
	cfg := &config.Config{Limits: limits, Cloud: config.Cloud{JobLogs: true}}
	e := configEditor(src, st, cfg)
	if e == nil || e.Source != "org/repo/host.toml@main" || e.Commit != "abc" || len(e.Values) != 8 || e.Values["cloud_actions"] != "safe" || e.Values["terminal"] != "false" || e.Values["job_logs"] != "true" || e.Values["memory_budget"] != "2GiB" || e.Values["default_job_mem"] != "512MiB" {
		t.Fatalf("editor: %+v", e)
	}
	st.Pending = "def"
	if configEditor(src, st, cfg) != nil {
		t.Fatal("exposed pending config")
	}
	st.Pending = ""
	src.Ref = "other"
	if configEditor(src, st, cfg) != nil {
		t.Fatal("exposed stale config")
	}
}
