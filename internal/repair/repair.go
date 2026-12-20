// Package repair tracks the steps runner-warden takes by itself to set up or
// mend a machine: each step's state, its last error and when a failed step is
// tried again. Failures back off from Base, doubling up to Max.
package repair

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// Defaults for a Tracker's backoff.
const (
	DefaultBase = time.Minute
	DefaultMax  = time.Hour
)

type key struct{ machine, step string }

// Tracker holds the state of every step. The zero value is not ready: use New.
type Tracker struct {
	Base, Max time.Duration
	Now       func() time.Time

	mu sync.Mutex
	m  map[key]*core.Repair
}

// New returns a Tracker with the default backoff.
func New() *Tracker {
	return &Tracker{Base: DefaultBase, Max: DefaultMax, Now: time.Now, m: map[key]*core.Repair{}}
}

func (t *Tracker) get(machine string, os core.OS, step string) *core.Repair {
	k := key{machine, step}
	r := t.m[k]
	if r == nil {
		r = &core.Repair{Machine: machine, OS: os, Step: step, State: core.RepairPending}
		t.m[k] = r
	}
	return r
}

// Due reports whether the step may run now: not running, and not failed with
// its retry still ahead.
func (t *Tracker) Due(machine, step string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.m[key{machine, step}]
	switch {
	case r == nil:
		return true
	case r.State == core.RepairRunning:
		return false
	case r.State == core.RepairFailed:
		return !t.Now().Before(r.NextTry)
	}
	return true
}

// Pending records that the step is wanted but not running, keeping any
// earlier error and retry time so status still says why.
func (t *Tracker) Pending(machine string, os core.OS, step string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.get(machine, os, step)
	if r.State == core.RepairOK {
		r.State = core.RepairPending
	}
}

// Start records an attempt.
func (t *Tracker) Start(machine string, os core.OS, step string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.get(machine, os, step)
	r.State, r.LastTry = core.RepairRunning, t.Now()
}

// Done records an attempt's outcome: a failure is retried after a backoff
// that doubles with each failure in a row.
func (t *Tracker) Done(machine string, os core.OS, step string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.get(machine, os, step)
	now := t.Now()
	if r.LastTry.IsZero() {
		r.LastTry = now
	}
	if err == nil {
		r.State, r.Error, r.Attempts, r.NextTry = core.RepairOK, "", 0, time.Time{}
		return
	}
	r.State, r.Error = core.RepairFailed, err.Error()
	r.Attempts++
	r.NextTry = now.Add(t.backoff(r.Attempts))
}

func (t *Tracker) backoff(n int) time.Duration {
	d := t.Base
	for i := 1; i < n && d < t.Max; i++ {
		d *= 2
	}
	return min(d, t.Max)
}

// Forget drops a step (its machine left the config, or it no longer applies).
func (t *Tracker) Forget(machine, step string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, key{machine, step})
}

// Get returns a step's state.
func (t *Tracker) Get(machine, step string) (core.Repair, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.m[key{machine, step}]
	if r == nil {
		return core.Repair{}, false
	}
	return *r, true
}

// List returns every step, by machine then step.
func (t *Tracker) List() []core.Repair {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]core.Repair, 0, len(t.m))
	for _, r := range t.m {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b core.Repair) int {
		return cmp.Or(cmp.Compare(a.Machine, b.Machine), cmp.Compare(a.Step, b.Step))
	})
	return out
}
