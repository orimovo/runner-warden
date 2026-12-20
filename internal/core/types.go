// Package core holds the types and interfaces shared by every runner-warden
// package. It has no dependencies on other internal packages.
package core

import (
	"context"
	"time"

	"github.com/orimovo/runner-warden/internal/console"
)

// OS is a runner operating system; each OS has its own label and scale set.
type OS string

// Supported operating systems.
const (
	Linux   OS = "linux"
	Windows OS = "windows"
	MacOS   OS = "macos"
)

// Target is a GitHub owner (org) or a single repo that runners serve.
type Target struct {
	Owner       string // org or user login
	Repo        string // empty for an org target
	RunnerGroup string // org targets only; "" means the default group
}

// IsOrg reports whether runners register at org level.
func (t Target) IsOrg() bool { return t.Repo == "" }

// URL is the registration URL used by the scale-set API.
func (t Target) URL() string {
	if t.IsOrg() {
		return "https://github.com/" + t.Owner
	}
	return "https://github.com/" + t.Owner + "/" + t.Repo
}

// String is owner or owner/repo.
func (t Target) String() string {
	if t.IsOrg() {
		return t.Owner
	}
	return t.Owner + "/" + t.Repo
}

// ScaleSetKey identifies one scale set this instance owns.
type ScaleSetKey struct {
	Target Target
	OS     OS
}

// Job is what the scale-set service tells us about a job.
type Job struct {
	JobID       string // service GUID
	RunID       int64  // workflow run id (REST)
	Owner       string
	Repo        string
	WorkflowRef string // owner/repo/.github/workflows/x.yml@ref
	Name        string // job display name
	Event       string // push, pull_request, workflow_dispatch, ...
	Labels      []string
	QueueTime   time.Time
	AssignedAt  time.Time
	RunnerName  string // set once started
	RunnerID    int
	Result      string // set once completed
	ScaleSet    ScaleSetKey
}

// LaneJob is a job and the lane it was assigned to.
type LaneJob struct {
	Lane int
	Job  Job
}

// Mount is a host directory exposed to a runner and its job containers.
type Mount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// RunnerSpec is everything a backend needs to start one ephemeral runner.
type RunnerSpec struct {
	Name      string
	JITConfig string
	ScaleSet  ScaleSetKey
	MemBytes  int64  // reservation; backends may use it as a hard limit
	CPUSet    string // pinned cpus, "" for shared
	Env       map[string]string
	Mounts    []Mount
	Image     string // backend-specific; "" for default
	Devices   []string
	// KeepTools are the tool-cache pins the job's repo declares (keep_tools
	// in .github/runner-warden.yml); nil when they could not be read, which
	// leaves the repo's earlier pins in place.
	KeepTools *ToolPins
	// Rust is the toolchain the job's repo pins, which Windows and macOS
	// backends install on the machine before the runner starts; nil when it
	// pins none. (Linux pre-installs into the scope's cache instead.)
	Rust *RustPin
	// Tools are the catalogue names the job's repo asks for on this OS
	// (tools in .github/runner-warden.yml); Windows and macOS install the
	// missing ones before the runner starts. Unknown names are skipped.
	Tools []string
}

// RustPin is a validated rust-toolchain.toml, ready to install.
type RustPin struct {
	Channel string
	Key     string   // names this exact install: the marker file
	Args    []string // rustup's arguments
}

// ToolPins are one repo's keep_tools.
type ToolPins struct {
	Repo     string   // owner/repo
	Patterns []string // empty: the repo pins nothing
}

// Handle identifies a running runner inside a backend.
type Handle struct {
	RunnerName string
	BackendID  string // container id, VM id, pid ...
	StartedAt  time.Time
}

// Usage is a point-in-time resource sample for a runner and its children.
type Usage struct {
	CPUSeconds float64
	MemCurrent int64
	MemPeak    int64 // peak anonymous memory where available
	IOBytes    int64
	LogBytes   int64 // runner diagnostic log size, for hang detection
	OOMKills   int
	Alive      bool
	Detail     string // why the backend judged the runner alive or not, for logs
	SampledAt  time.Time
}

// PersistentContainer is a container that outlives runners (opted in by name)
// and runs outside the scheduler's ledger.
type PersistentContainer struct {
	Name string `json:"name"`
	Mem  int64  `json:"mem_current"`
}

// Caps describes what a backend can do.
type Caps struct {
	OS            OS
	MemLimits     bool  // enforces MemBytes
	FixedMemBytes int64 // VM backends: memory reserved per instance regardless of job
	MaxConcurrent int   // 0 = unlimited
	DockerInJob   bool
}

// Backend runs ephemeral runners on one platform.
type Backend interface {
	Caps() Caps
	// Prepare is called once at daemon start (pull images, boot nothing).
	Prepare(ctx context.Context) error
	Start(ctx context.Context, spec RunnerSpec) (Handle, error)
	Stats(ctx context.Context, h Handle) (Usage, error)
	// Stop terminates the runner (grace, then kill).
	Stop(ctx context.Context, h Handle, grace time.Duration) error
	// Cleanup removes everything the runner and its jobs created. It must be
	// safe to call repeatedly and on runners that never started.
	Cleanup(ctx context.Context, runnerName string) error
	// List returns runners this instance owns (by metadata, never by name).
	List(ctx context.Context) ([]Handle, error)
}

// ConsoleReader is a backend that can read the console output of the job a
// runner is running (its _diag/pages), for runner-warden Cloud's job view.
// It is only asked while the host allows it (cloud.job_logs) and someone
// has that job open.
type ConsoleReader interface {
	Console(ctx context.Context, h Handle) ([]console.File, error)
}

// ToolVersion is one installed version in a guest's shared tool cache.
type ToolVersion struct {
	Name     string    `json:"name"` // tool/version, e.g. flutter/3.24.0
	Bytes    int64     `json:"bytes"`
	LastUsed time.Time `json:"last_used"`
	Pinned   bool      `json:"pinned,omitempty"`
	PinnedBy string    `json:"pinned_by,omitempty"` // repo whose keep_tools pins it; "" for the host config
}

// TartVM is a VM or cached image on a Mac. In HostDisk.Unused it is one
// runner-warden does not use: only a person deletes it (cleanup, or the
// cloud's Storage page, after typing its name).
type TartVM struct {
	Name    string `json:"name"`
	Source  string `json:"source"` // local, or OCI for a cached image
	State   string `json:"state"`
	Bytes   int64  `json:"bytes"` // allocated on disk; clones may share some of it
	Comment string `json:"comment"`
}

// HostDisk is a VM host's disk as last checked: the guest's own disk and the
// host filesystem holding the VM are separate, so each is reported.
type HostDisk struct {
	Host         string        `json:"host"`
	Machine      string        `json:"machine,omitempty"` // hosts on one Mac share it
	CheckedAt    time.Time     `json:"checked_at"`
	GuestFree    int64         `json:"guest_free"` // -1 unknown
	GuestSize    int64         `json:"guest_size"`
	MinGuestFree int64         `json:"min_guest_free"`
	HostFree     int64         `json:"host_free"` // -1 unknown
	HostSize     int64         `json:"host_size"`
	MinHostFree  int64         `json:"min_host_free"`
	Paused       string        `json:"paused,omitempty"` // why it takes no jobs
	ToolCache    int64         `json:"tool_cache"`       // -1 not measured yet
	ToolCacheMax int64         `json:"tool_cache_max"`   // 0 no budget
	ToolTarget   int64         `json:"tool_cache_target"`
	Tools        []ToolVersion `json:"tools,omitempty"`   // most recently used first
	Evicted      []ToolVersion `json:"evicted,omitempty"` // removed by the last trim
	Abandoned    int           `json:"abandoned_removed"` // runner dirs reclaimed since start
	Unused       []TartVM      `json:"unused_vms,omitempty"`
	// VMs are the tart VMs runner-warden runs on this Mac (this host's and
	// its siblings'), as tart lists them.
	VMs []TartVM `json:"vms,omitempty"`
	// GuestCaches is what the guest's rebuildable caches (Xcode
	// DerivedData, simulator caches, Homebrew, SwiftPM, CocoaPods) hold,
	// and AbandonedBytes the runner dirs left by failed cleanups; -1 not
	// measured yet.
	GuestCaches    int64 `json:"guest_caches"`
	AbandonedBytes int64 `json:"abandoned_bytes"`
}

// HostCleanup is the outcome of a cleanup run on request on one VM host.
type HostCleanup struct {
	Host          string        `json:"host"`
	DryRun        bool          `json:"dry_run,omitempty"`
	Error         string        `json:"error,omitempty"`
	Before        HostDisk      `json:"before"`
	After         HostDisk      `json:"after"`
	CachesCleared bool          `json:"caches_cleared,omitempty"`
	Tools         []ToolVersion `json:"tools,omitempty"`     // removed, or would be
	Abandoned     []string      `json:"abandoned,omitempty"` // runner dirs removed, or would be
}

// Cleanup item classes: how `runner-warden cleanup` treats an item.
const (
	// CleanAuto is rebuildable and also removed by the automatic passes;
	// ticked by default.
	CleanAuto = "auto"
	// CleanReview may hold something a person still wants (a volume, a kept
	// work folder); unticked by default.
	CleanReview = "review"
	// CleanConfirm cannot be undone and runner-warden can't tell whether it
	// is still needed (a Tart VM or image): removed only after the person
	// types its name, never by an automatic pass.
	CleanConfirm = "confirm"
)

// CleanupItem is one thing `runner-warden cleanup` can remove on a host.
type CleanupItem struct {
	ID    string `json:"id"` // unique on its host: images, build-cache, volumes, caches, vm:<name>
	Label string `json:"label"`
	Bytes int64  `json:"bytes"` // -1 when it can't be sized beforehand
	Class string `json:"class"`
	Name  string `json:"name,omitempty"` // CleanConfirm: what the person types
	// Detail says, in plain words, where the item is and what deleting it
	// does.
	Detail string `json:"detail,omitempty"`
}

// Storage kinds: what runner-warden keeps on a machine's disk.
const (
	UseTartVM       = "tart-vm"            // a tart VM's disk on a Mac
	UseTartImage    = "tart-image"         // a cached OCI image on a Mac
	UseToolCache    = "tool-cache"         // a Mac guest's shared tool cache
	UseGuestCaches  = "guest-caches"       // a Mac guest's rebuildable caches and abandoned runner dirs
	UseDockerImages = "docker-images"      // Docker images on a Linux host
	UseBuildCache   = "docker-build-cache" // Docker build cache on a Linux host
	UseAutoCache    = "auto-cache"         // automatic caches (auto_cache) on a Linux host
	UseWindowsVM    = "windows-vm"         // a Windows VM's disk and state on its Linux host
	UseWindowsWork  = "windows-work"       // job folders under windows.work_dir
)

// StorageUse is one kind of storage runner-warden uses on a machine.
type StorageUse struct {
	Kind  string `json:"kind"`
	Label string `json:"label"` // what it is and where
	Bytes int64  `json:"bytes"`
	// Within names the item whose disk holds this one (a guest's tool cache
	// is inside its VM's disk): it is shown, but not added to the total
	// again.
	Within string `json:"within,omitempty"`
	// Unused marks a tart VM or image runner-warden does not use; it can be
	// deleted from the cleanup plan once its name is typed.
	Unused bool `json:"unused,omitempty"`
}

// UsedBytes is the storage a list of uses takes up, each counted once.
func UsedBytes(us []StorageUse) int64 {
	var n int64
	for _, u := range us {
		if u.Within == "" && u.Bytes > 0 {
			n += u.Bytes
		}
	}
	return n
}

// CleanupHost is one host's cleanup: what could go (a plan) or what went
// (a run).
type CleanupHost struct {
	Host string `json:"host"`
	Kind string `json:"kind"` // linux, linux-host, mac, windows
	// Machine names the computer whose disk Free and Size are: hosts that
	// are VMs on one Mac share it.
	Machine string `json:"machine,omitempty"`
	// Inside names the machine whose disk holds this one's (a Windows VM
	// on a Linux host): the fleet total counts it there.
	Inside string `json:"inside,omitempty"`
	// Usage is what runner-warden keeps on the machine, by kind, and Used
	// its total (UsedBytes); a plan only.
	Usage  []StorageUse  `json:"usage,omitempty"`
	Used   int64         `json:"used,omitempty"`
	Free   int64         `json:"free"` // bytes free where the items live; -1 unknown
	Size   int64         `json:"size"`
	Note   string        `json:"note,omitempty"`
	Items  []CleanupItem `json:"items,omitempty"`
	Freed  int64         `json:"freed,omitempty"` // a run: bytes reclaimed, as far as known
	Done   []string      `json:"done,omitempty"`  // a run: item IDs carried out
	Kept   []string      `json:"kept,omitempty"`  // a run: what was left, and why
	Error  string        `json:"error,omitempty"`
	DryRun bool          `json:"dry_run,omitempty"`
}
