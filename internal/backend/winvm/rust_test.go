package winvm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

var pin = &core.RustPin{Channel: "1.91.1", Key: "1.91.1-abc", Args: []string{"toolchain", "install", "1.91.1", "--no-self-update"}}

const installMark = "$m=Join-Path $ready"

func (f *fakeExec) count(sub string) int {
	n := 0
	for _, s := range f.scripts() {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func TestRustOneInstallUnderConcurrentGrants(t *testing.T) {
	f := newHostFixture(t)
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, installMark) {
			time.Sleep(20 * time.Millisecond)
			return "rw-rust=installed\r\n", "", 0, nil
		}
		return defaultGuest(s)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.pool.ensureRust(context.Background(), f.pool.vms["pc"], pin)
		}()
	}
	wg.Wait()
	if n := f.ex.count(installMark); n != 1 {
		t.Fatalf("installs %d", n)
	}
	calls := len(f.ex.scripts())
	f.pool.ensureRust(context.Background(), f.pool.vms["pc"], pin)
	if len(f.ex.scripts()) != calls {
		t.Fatal("a marker hit must make no SSH call")
	}
}

func TestRustFailureNeverBlocksTheJob(t *testing.T) {
	f := newHostFixture(t)
	var fails atomic.Int32
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, installMark) {
			fails.Add(1)
			return "", "", -1, errors.New("boom")
		}
		return defaultGuest(s)
	}
	f.setUp("pc", time.Now())
	s := spec("rw-h1-pc", "pc")
	s.Rust = pin
	if _, err := f.pool.Start(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	f.pool.ensureRust(context.Background(), f.pool.vms["pc"], pin)
	if fails.Load() != 2 {
		t.Fatalf("a failure is retried: %d", fails.Load())
	}
	js, _ := f.ex.find(installMark)
	if st, ok := f.ex.find("Register-ScheduledTask"); !ok || js.script == st.script {
		t.Fatal("the job must still start")
	}
}

func TestRustScriptQuotesArguments(t *testing.T) {
	s := rustInstallScript(core.RustPin{Channel: "a'; x", Key: "k'y", Args: []string{"toolchain", "$(y)'z"}})
	for _, want := range []string{`$ch='a''; x'`, `'k''y'`, `$a=@('toolchain', '$(y)''z')`} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %s", want)
		}
	}
}

func TestPruneRustSkipsBusyAndRunsDaily(t *testing.T) {
	f := newHostFixture(t)
	ctx := context.Background()
	f.setUp("pc", time.Now())
	if _, err := f.pool.Start(ctx, spec("rw-h1-pc", "pc")); err != nil {
		t.Fatal(err)
	}
	const prune = "$stale=@()"
	f.pool.PruneRust(ctx)
	if f.ex.count(prune) != 0 {
		t.Fatal("pruned a machine running a job")
	}
	if err := f.pool.Cleanup(ctx, "rw-h1-pc"); err != nil {
		t.Fatal(err)
	}
	f.pool.PruneRust(ctx)
	f.pool.PruneRust(ctx)
	if n := f.ex.count(prune); n != 1 {
		t.Fatalf("prunes %d", n)
	}
}
