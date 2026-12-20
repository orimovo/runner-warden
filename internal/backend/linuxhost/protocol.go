// Package linuxhost runs Linux runners on separate machines. The daemon keeps
// the scale sets and the scheduler; a remote host only runs the Docker
// backend, driven one operation at a time by "runner-warden agent" over SSH.
// Hosts join a hostpool.Pool.
package linuxhost

import (
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// Operations an agent serves.
const (
	OpPing    = "ping"
	OpPrepare = "prepare"
	OpStart   = "start"
	OpStats   = "stats"
	OpStop    = "stop"
	OpCleanup = "cleanup"
	OpList    = "list"
	OpAdopt   = "adopt"
	OpCaches  = "caches"  // measure the automatic caches, trim them to CacheMax
	OpDiskGC  = "diskgc"  // plan or run an image and build cache pass on the host's Docker
	OpConsole = "console" // the tail of a runner's job console pages (cloud.job_logs)
	OpRustup  = "rustup"  // install a repo's pinned Rust toolchain into an automatic cache
)

// DiskGC is an OpDiskGC request: a dry run plans; a run removes the picked
// parts. Images in use by any container, and the runner image, are kept.
type DiskGC struct {
	DryRun     bool          `json:"dry_run,omitempty"`
	Images     bool          `json:"images,omitempty"`
	BuildCache bool          `json:"build_cache,omitempty"`
	UnusedFor  time.Duration `json:"unused_for"`
}

// DiskGCResult is the host's answer to OpDiskGC.
type DiskGCResult struct {
	Images          int   `json:"images"`
	ImageBytes      int64 `json:"image_bytes"`
	BuildCacheBytes int64 `json:"build_cache_bytes"` // -1 unknown
	// A plan's totals: all Docker images and the whole build cache (-1
	// unknown). Totals is false from an agent too old to send them.
	Totals          bool   `json:"totals,omitempty"`
	ImagesTotal     int64  `json:"images_total,omitempty"`
	BuildCacheTotal int64  `json:"build_cache_total,omitempty"`
	Free            int64  `json:"free"` // the Docker disk, -1 unknown
	Size            int64  `json:"size"`
	Note            string `json:"note,omitempty"`
	// Log is a run's commands as it ran them (docker image rm …), for the
	// person following it; older agents send none.
	Log []string `json:"log,omitempty"`
}

// AgentConfig is the part of the daemon's Linux configuration a remote host
// runs with. Paths that are the host's own (state, sockets, binary) are not
// sent: the agent derives them from Instance.
type AgentConfig struct {
	Instance        string            `json:"instance"`
	Prefix          string            `json:"prefix"`
	HostID          string            `json:"host_id"`
	Image           string            `json:"image"`
	RunnerUID       int               `json:"runner_uid,omitempty"`
	TmpfsSize       int64             `json:"tmpfs_size,omitempty"`
	OOMScoreAdj     int               `json:"oom_score_adj,omitempty"`
	AllowedBinds    []string          `json:"allowed_binds,omitempty"`
	PersistentNames []string          `json:"persistent_names,omitempty"`
	Caches          []config.Cache    `json:"caches,omitempty"`
	Builds          map[string]string `json:"builds,omitempty"` // image tag -> Dockerfile, built on demand
	LogLevel        string            `json:"log_level,omitempty"`
}

// Request is one agent call, sent as JSON on stdin.
type Request struct {
	Op     string           `json:"op"`
	Config AgentConfig      `json:"config"`
	Spec   *core.RunnerSpec `json:"spec,omitempty"`
	Handle *core.Handle     `json:"handle,omitempty"`
	Runner string           `json:"runner,omitempty"`
	Grace  time.Duration    `json:"grace,omitempty"`
	// RegistryToken is the GitHub token the daemon pulls ghcr.io images
	// with ("" for none): the host uses it unless it has its own ghcr.io
	// sign-in. It travels on stdin, never in a command line.
	RegistryToken string `json:"registry_token,omitempty"`
	// OpCaches: the budget and the scopes in use on the host.
	CacheMax   int64    `json:"cache_max,omitempty"`
	CacheInUse []string `json:"cache_in_use,omitempty"`
	// OpDiskGC.
	GC *DiskGC `json:"gc,omitempty"`
	// OpRustup.
	Rust *toolchain.RustInstall `json:"rust,omitempty"`
}

// Response is the agent's answer, written as JSON on stdout.
type Response struct {
	Version string            `json:"version"`
	Arch    string            `json:"arch,omitempty"`
	Handle  core.Handle       `json:"handle,omitzero"`
	Handles []core.Handle     `json:"handles,omitempty"`
	Usage   core.Usage        `json:"usage,omitzero"`
	Caches  []autocache.Usage `json:"caches,omitempty"` // kept, most recent first
	Removed []autocache.Usage `json:"removed,omitempty"`
	GC      *DiskGCResult     `json:"gc,omitempty"`
	Console []console.File    `json:"console,omitempty"`
	Rust    string            `json:"rust,omitempty"` // OpRustup: a toolchain.Outcome
	// OpPing: the host's memory and logical CPUs, to size a host whose config
	// sets neither max_concurrent nor memory_budget. 0 = unknown.
	MemTotal int64  `json:"mem_total,omitempty"`
	CPUs     int    `json:"cpus,omitempty"`
	Error    string `json:"error,omitempty"`
}
