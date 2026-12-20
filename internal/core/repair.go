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
