package core

import "time"

// Repair states: where a machine's self-setup step stands.
const (
	RepairPending = "pending" // wanted, not tried yet (or the machine is down)
	RepairRunning = "running"
	RepairOK      = "ok"
	RepairFailed  = "failed" // retried at NextTry
)

// Repair steps runner-warden takes by itself to set up or mend a machine.
const (
	StepHostSetup = "host-setup" // Windows host baseline and runner files
	StepPackages  = "packages"   // [[windows.package]]
	StepMacSetup  = "setup"      // [macos] setup in the guest
)

// Repair is one machine's self-setup step as last attempted, shown in status
// and sent to the cloud so a failure is seen without reading logs.
type Repair struct {
	Machine  string    `json:"machine"`
	OS       OS        `json:"os"`
	Step     string    `json:"step"`
	State    string    `json:"state"`
	Error    string    `json:"error,omitempty"`
	Attempts int       `json:"attempts,omitempty"` // failures in a row
	LastTry  time.Time `json:"last_try,omitzero"`
	NextTry  time.Time `json:"next_try,omitzero"` // set while failed
}

// OpGuard starts an operation that a restart in place must wait for (an
// install, a VM start) and returns the func that ends it. It refuses with an
// error while a restart is waiting; the caller then skips the work and tries
// again on its next pass. A nil OpGuard tracks nothing.
type OpGuard func(name string) (end func(), err error)

// Begin runs g, or returns a no-op end when g is nil.
func (g OpGuard) Begin(name string) (end func(), ok bool) {
	if g == nil {
		return func() {}, true
	}
	end, err := g(name)
	if err != nil {
		return nil, false
	}
	return end, true
}
