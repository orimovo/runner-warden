package toolchain

import (
	"context"
	"strings"
	"sync"
	"time"
)

// machineMemoFor is how long a finished install is not asked for again.
// Short, so a rebuilt machine is noticed and the guest's marker (its mtime is
// the last use) stays far younger than the prune age.
const machineMemoFor = time.Hour

// Machines serialises toolchain installs per machine and remembers the ones
// that finished, so a warm job costs no SSH call. Windows and macOS keep one
// rustup home per machine, where parallel installs collide. The zero value is
// ready.
type Machines struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
	done  map[machineKey]memo
}

type machineKey struct{ machine, key string }

type memo struct {
	out Outcome
	at  time.Time
}

// Lock holds the machine's install lock until the returned func is called.
// It gives up when ctx ends.
func (m *Machines) Lock(ctx context.Context, machine string) (unlock func(), err error) {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]chan struct{}{}
	}
	l := m.locks[machine]
	if l == nil {
		l = make(chan struct{}, 1)
		m.locks[machine] = l
	}
	m.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Machines) hit(k machineKey) (Outcome, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.done[k]
	return e.out, ok && time.Since(e.at) < machineMemoFor
}

// Ensure runs install for key on machine unless it finished recently. A
// failed install is not remembered. A cached answer is Cached, or NoRustup
// for a machine without rustup. InstallTimeout covers the wait for the lock
// too, so no job is held longer than that.
func (m *Machines) Ensure(ctx context.Context, machine, key string, install func(context.Context) (Outcome, error)) (Outcome, error) {
	k := machineKey{machine, key}
	if out, ok := m.hit(k); ok {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	unlock, err := m.Lock(ctx, machine)
	if err != nil {
		return "", err
	}
	defer unlock()
	if out, ok := m.hit(k); ok {
		return out, nil
	}
	out, err := install(ctx)
	if err != nil {
		return "", err
	}
	later := Cached
	if out == NoRustup {
		later = NoRustup
	}
	m.mu.Lock()
	if m.done == nil {
		m.done = map[machineKey]memo{}
	}
	m.done[k] = memo{out: later, at: time.Now()}
	m.mu.Unlock()
	return out, nil
}

// Forget drops what is remembered about machine (after a prune).
func (m *Machines) Forget(machine string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.done {
		if k.machine == machine {
			delete(m.done, k)
		}
	}
}

// ParseOutcome reads the "rw-rust=<outcome>" line a guest install script
// prints; "" when there is none.
func ParseOutcome(out string) Outcome {
	for _, f := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(f, "rw-rust="); ok {
			return Outcome(v)
		}
	}
	return ""
}
