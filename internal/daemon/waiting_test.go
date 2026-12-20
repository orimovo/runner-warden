package daemon

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/scheduler"
	"github.com/orimovo/runner-warden/internal/store"
)

func TestWaitingJobsCrossARestart(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	start := func() *Daemon {
		return &Daemon{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), sched: scheduler.New(scheduler.Options{})}
	}
	old := start()
	old.sched.Drain(true)
	key := core.ScaleSetKey{Target: core.Target{Owner: "a", Repo: "r"}, OS: core.Linux}
	old.sched.Assigned(key, 1, core.Job{JobID: "j1", Owner: "a", Repo: "r", Name: "big"})
	old.saveWaitingJobs()

	next := start()
	next.rememberJobs()
	got := next.sched.Waiting()
	if len(got) != 1 || got[0].Job.JobID != "j1" || got[0].Job.ScaleSet != key {
		t.Fatalf("waiting=%+v", got)
	}
}
