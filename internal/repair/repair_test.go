package repair

import (
	"errors"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

func TestBackoffDoublesToMaxAndResetsOnSuccess(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tr := New()
	tr.Now = func() time.Time { return now }
	tr.Base, tr.Max = time.Minute, 5*time.Minute

	if !tr.Due("pc", core.StepHostSetup) {
		t.Fatal("an unknown step is due")
	}
	tr.Start("pc", core.Windows, core.StepHostSetup)
	if tr.Due("pc", core.StepHostSetup) {
		t.Fatal("a running step is not due")
	}
	var waits []time.Duration
	for range 4 {
		tr.Done("pc", core.Windows, core.StepHostSetup, errors.New("boom"))
		r, _ := tr.Get("pc", core.StepHostSetup)
		waits = append(waits, r.NextTry.Sub(now))
		if tr.Due("pc", core.StepHostSetup) {
			t.Fatal("a failed step waits for its retry")
		}
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("waits %v, want %v", waits, want)
		}
	}
	r, _ := tr.Get("pc", core.StepHostSetup)
	if r.State != core.RepairFailed || r.Error == "" || r.Attempts != 4 {
		t.Fatalf("%+v", r)
	}
	now = now.Add(5 * time.Minute)
	if !tr.Due("pc", core.StepHostSetup) {
		t.Fatal("due once the retry time has come")
	}
	tr.Done("pc", core.Windows, core.StepHostSetup, nil)
	r, _ = tr.Get("pc", core.StepHostSetup)
	if r.State != core.RepairOK || r.Error != "" || r.Attempts != 0 || !r.NextTry.IsZero() {
		t.Fatalf("success clears the failure: %+v", r)
	}
}

func TestPendingKeepsLastError(t *testing.T) {
	tr := New()
	tr.Done("mac", core.MacOS, core.StepMacSetup, errors.New("brew"))
	tr.Pending("mac", core.MacOS, core.StepMacSetup)
	if r, _ := tr.Get("mac", core.StepMacSetup); r.State != core.RepairFailed || r.Error != "brew" {
		t.Fatalf("pending must not hide a failure: %+v", r)
	}
	tr.Done("mac", core.MacOS, core.StepMacSetup, nil)
	tr.Pending("mac", core.MacOS, core.StepMacSetup)
	if r, _ := tr.Get("mac", core.StepMacSetup); r.State != core.RepairPending {
		t.Fatalf("%+v", r)
	}
	if l := tr.List(); len(l) != 1 || l[0].Machine != "mac" {
		t.Fatalf("%+v", l)
	}
	tr.Forget("mac", core.StepMacSetup)
	if len(tr.List()) != 0 {
		t.Fatal("forgotten")
	}
}
