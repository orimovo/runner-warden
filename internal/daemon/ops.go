package daemon

import (
	"errors"
	"sort"
	"sync"
	"time"
)

// opsWaitMax bounds how long a restart in place waits for operations to
// finish: a stuck one must not keep a new config out for good.
const opsWaitMax = 30 * time.Minute

// errRestarting refuses an operation asked for while a restart waits for the
// ones already running.
var errRestarting = errors.New("runner-warden is restarting to apply a change; try again in a minute")

// ops counts operations that a restart in place would cut short, such as a
// cleanup freeing space. A restart waits for them, and refuses new ones
// meanwhile so the wait ends.
type ops struct {
	mu      sync.Mutex
	running map[string]int
	holds   int           // drains in force: new ops are refused while > 0
	idle    chan struct{} // closed when the last running op ends while draining
}

// BeginOp records an operation a restart in place waits for, as begin does;
// backends get it as their core.OpGuard.
func (d *Daemon) BeginOp(name string) (end func(), err error) { return d.ops.begin(name) }

// begin records an operation; end must be called when it finishes. It
// refuses while a restart is waiting.
func (o *ops) begin(name string) (end func(), err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.holds > 0 {
		return nil, errRestarting
	}
	if o.running == nil {
		o.running = map[string]int{}
	}
	o.running[name]++
	var once sync.Once
	return func() { once.Do(func() { o.end(name) }) }, nil
}

func (o *ops) end(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running[name]--; o.running[name] <= 0 {
		delete(o.running, name)
	}
	if len(o.running) == 0 && o.idle != nil {
		close(o.idle)
		o.idle = nil
	}
}

// drain refuses new operations until resume and returns the names of those
// still running and a channel closed once they have all ended (nil when
// none run). Each drain needs its own resume.
func (o *ops) drain() (names []string, idle <-chan struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.holds++
	if len(o.running) == 0 {
		return nil, nil
	}
	for n := range o.running {
		names = append(names, n)
	}
	sort.Strings(names)
	if o.idle == nil {
		o.idle = make(chan struct{})
	}
	return names, o.idle
}

// resume ends one drain: operations are taken again once none is in force.
func (o *ops) resume() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.holds = max(o.holds-1, 0)
}
