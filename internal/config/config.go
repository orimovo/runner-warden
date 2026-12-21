// Package config loads and validates an instance's config.toml.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/docker/go-units"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/registryauth"
)

// SchemaVersion is bumped on incompatible config changes.
const SchemaVersion = 1

// The GitHub account that publishes runner-warden, and what is derived from
// it: the one place the owner is named outside import paths.
const (
	GitHubOwner = "orimovo"
	ReleaseRepo = GitHubOwner + "/runner-warden"
)

// DefaultLinuxImage is GitHub's own runner image: public, and the smallest
// image that can run a job. It is used when the config names no image, base
// or Dockerfile; setup asks which one to use.
const DefaultLinuxImage = "ghcr.io/actions/actions-runner:latest"

// imageRefRe is the shape of an image reference: it goes into a Dockerfile's
// FROM line, so nothing that could start another instruction.
var (
	imageRefRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
	runnerVersionRe = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+$`)
	fromLineRe      = regexp.MustCompile(`(?mi)^[ \t]*FROM[ \t]+\S`)
	sha256Re        = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// dockerfileTrusted refuses a Dockerfile someone other than the user running
// runner-warden (root, for the service) could rewrite: whoever writes that
// file chooses the image every job runs in. A file not written yet (setup
// shows its plan first) passes.
func dockerfileTrusted(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return nil //nolint:nilerr // not there yet, or unreadable: the read error is reported instead
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or by everyone: chmod 644 it", path)
	}
	if uid := fileUID(fi); uid > 0 && uid != os.Geteuid() {
		return fmt.Errorf("%s must be owned by root or the user running runner-warden: copy it to %s/<instance>/", path, EtcDir)
	}
	return nil
}

// RegistryAuthPath is where an instance keeps its registry sign-ins.
func RegistryAuthPath(instance string) string {
	return filepath.Join(EtcDir, instance, registryauth.FileName)
}

// Size is a byte count written as "22GiB", "512MiB", ...
type Size int64

// UnmarshalText parses a human size such as "8GiB".
func (s *Size) UnmarshalText(b []byte) error {
	v, err := units.RAMInBytes(string(b))
	if err != nil {
		return fmt.Errorf("invalid size %q: %w", b, err)
	}
	*s = Size(v)
	return nil
}

// MarshalText renders the size in human form.
func (s Size) MarshalText() ([]byte, error) { return []byte(units.BytesSize(float64(s))), nil }

// Duration is a time.Duration written as "40m", "6h", ...
type Duration time.Duration

// UnmarshalText parses a Go duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", b, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalText renders the duration as a Go duration string.
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the on-disk runner-warden configuration.
type Config struct {
	SchemaVersion int    `toml:"schema_version"`
	Prefix        string `toml:"prefix"`
	Instance      string `toml:"instance"`
	StateDir      string `toml:"state_dir"`
	CacheDir      string `toml:"cache_dir"`
	LogLevel      string `toml:"log_level"`
	// ControlGroup owns the control socket (0660): its members use the CLI
	// without sudo. Default "runner-warden"; "root" keeps it to root.
	ControlGroup string `toml:"control_group"`

	GitHub    GitHub    `toml:"github"`
	Limits    Limits    `toml:"limits"`
	Linux     Linux     `toml:"linux"`
	Windows   Windows   `toml:"windows"`
	MacOS     MacOS     `toml:"macos"`
	Hang      Hang      `toml:"hang"`
	Stale     Stale     `toml:"stale"`
	ImageGC   ImageGC   `toml:"image_gc"`
	VolumeGC  VolumeGC  `toml:"volume_gc"`
	AutoCache AutoCache `toml:"auto_cache"`
	Caches    []Cache   `toml:"cache"`
	Costs     []Cost    `toml:"cost"`
	Targets   []Target  `toml:"target"`
	// SharedMachines are physical machines that carry more than one host
	// entry (a PC that is a [[windows.host]] and, through WSL, a
	// [[linux.host]]): their hosts share one job cap, divided by demand.
	SharedMachines []SharedMachine `toml:"shared_machine"`
	Cloud     Cloud     `toml:"cloud"`
	Sessions  []Session `toml:"sessions,omitempty"`
	// SessionTotal is divided equally between the Sessions users.
	SessionTotal *SessionTotal `toml:"session_total,omitempty"`
}

// Cloud caps what runner-warden Cloud may ask this host to do, whatever
// the dashboard says. It has no effect until the host is linked
// (`runner-warden cloud link`).
type Cloud struct {
	// Actions is "read-only" (reports only), "safe" (default: everything
	// but actions that cannot be undone) or "all".
	Actions string `toml:"actions,omitempty"`
	// JobLogs lets the host send a running job's console output (the tail
	// of its current steps, secrets masked by the runner) while someone has
	// that job open in Cloud. Off by default.
	JobLogs bool `toml:"job_logs,omitempty"`
	// Terminal permits isolated Linux commands only with actions = "all".
	Terminal bool `toml:"terminal,omitempty"`
}

// Values of cloud.actions.
const (
	CloudReadOnly = "read-only"
	CloudSafe     = "safe"
	CloudAll      = "all"
)

// CloudActions is the cap in force.
func (c *Config) CloudActions() string {
	if c.Cloud.Actions == "" {
		return CloudSafe
	}
	return c.Cloud.Actions
}

// CloudJobLogs says whether Cloud may be sent job output (cloud.job_logs).
func (c *Config) CloudJobLogs() bool { return c.Cloud.JobLogs }

// GitHub holds credentials settings.
type GitHub struct {
	TokenFile string `toml:"token_file"`
	// Registry says whether the token also pulls images from GitHub's
	// registry (ghcr.io): "token" (default) or "off". A stored
	// `registry login ghcr.io` always wins over it.
	Registry string `toml:"registry,omitempty"`
}

// RegistryToken and RegistryOff are the values of github.registry.
const (
	RegistryToken = "token"
	RegistryOff   = "off"
)

// Limits bounds resource use across all jobs.
type Limits struct {
	MemoryBudget     Size     `toml:"memory_budget"`     // hard ceiling for all jobs (slice MemoryMax)
	SwapMax          Size     `toml:"swap_max"`          // slice MemorySwapMax
	ReservedCores    string   `toml:"reserved_cores"`    // e.g. "0-1"
	MaxRunners       int      `toml:"max_runners"`       // 0 = unlimited
	DefaultJobMem    Size     `toml:"default_job_mem"`   // cost when nothing better is known
	LightThreshold   Size     `toml:"light_threshold"`   // jobs at or below may overtake
	RunnerOverhead   Size     `toml:"runner_overhead"`   // idle runner footprint
	HoldMax          Duration `toml:"hold_max"`          // a job held this long gets a parked runner
	AdmissionTimeout Duration `toml:"admission_timeout"` // hook wait before failing a job
	Lanes            int      `toml:"lanes"`             // lane scale sets per (target, OS)
	ReserveAfter     Duration `toml:"reserve_after"`     // oldest held job older than this blocks heavier overtakers
	HolGrace         Duration `toml:"hol_grace"`         // all lanes held this long => promote a parked runner
	MaxParked        int      `toml:"max_parked"`        // parked runners allowed host-wide
	ExternalReserved Size     `toml:"external_reserved"` // memory used outside the ledger
	// CPUBudget is how many logical CPUs jobs may reserve between them; 0 =
	// every logical CPU outside reserved_cores, negative = CPU unchecked.
	CPUBudget      float64 `toml:"cpu_budget"`
	DefaultJobCPUs float64 `toml:"default_job_cpus"` // CPU cost when no rule sets one
	// CPUOvercommit lets jobs reserve this many times cpu_budget between
	// them: reservations are worst cases, and jobs rarely use all their CPUs
	// at once. 1 (the default) admits strictly; memory is never overcommitted.
	CPUOvercommit float64 `toml:"cpu_overcommit"`
}

// Session limits one user's login sessions (agents, shells, tmux) on the
// daemon's own Linux host, which run outside the job slice.
type Session struct {
	User string `toml:"user"`
	// Restricted makes `setup` create the account without privileged groups or
	// sudo, and refuse one that has them.
	Restricted bool `toml:"restricted,omitempty"`
	// AuthorizedKeys are SSH public keys `setup` installs for a restricted user.
	AuthorizedKeys []string `toml:"authorized_keys,omitempty"`
	MemoryMax      Size     `toml:"memory_max,omitempty"` // user slice MemoryMax; 0 = unlimited
	SwapMax        Size     `toml:"swap_max,omitempty"`   // user slice MemorySwapMax; 0 = unlimited
	// Protect are path.Match globs on a process name or executable path.
	// Matches get ProtectScore; their children have it reset.
	Protect      []string `toml:"protect,omitempty"`
	ProtectScore int      `toml:"protect_score,omitempty"`
}

// SessionTotal is the memory and swap all Sessions users have between them.
type SessionTotal struct {
	MemoryMax Size `toml:"memory_max,omitempty"`
	SwapMax   Size `toml:"swap_max,omitempty"`
}

// SessionShares is Sessions with the limits in force: a user's own value, or
// an equal share of what SessionTotal has left after those.
func (c *Config) SessionShares() []Session {
	out := slices.Clone(c.Sessions)
	if c.SessionTotal == nil {
		return out
	}
	share := func(total Size, of func(*Session) *Size) {
		left, n := total, Size(0)
		for i := range out {
			if v := *of(&out[i]); v > 0 {
				left -= v
			} else {
				n++
			}
		}
		if total <= 0 || n == 0 {
			return
		}
		for i := range out {
			if v := of(&out[i]); *v == 0 {
				// Never 0, which would mean unlimited.
				*v = max(left/n, 1)
			}
		}
	}
	share(c.SessionTotal.MemoryMax, func(s *Session) *Size { return &s.MemoryMax })
	share(c.SessionTotal.SwapMax, func(s *Session) *Size { return &s.SwapMax })
	return out
}

// Linux configures the Docker backend.
type Linux struct {
	Enabled bool `toml:"enabled"`
	// Image, Base and Dockerfile are three ways to name the default runner
	// image; set one. Image is pulled as it is and must already hold the
	// Actions runner in /home/runner. Base is a Debian or Ubuntu image
	// runner-warden adds the runner to. Dockerfile is the path of a
	// Dockerfile runner-warden builds (see images/example).
	Image      string `toml:"image,omitempty"`
	Base       string `toml:"base,omitempty"`
	Dockerfile string `toml:"dockerfile,omitempty"`
	// RunnerVersion pins the actions/runner release added to Base; "" takes
	// the latest release at build time.
	RunnerVersion string `toml:"runner_version,omitempty"`
	// dockerfileText is Dockerfile's contents, read once by ApplyDefaults.
	dockerfileText string
	dockerfileErr  error

	DockerSocket string `toml:"docker_socket"`
	RunnerUID    int    `toml:"runner_uid"`
	TmpfsSize    Size   `toml:"tmpfs_size"`
	OOMScoreAdj  int    `toml:"oom_score_adj"`
	// AllowedBinds are host paths (absolute, not "/") jobs may bind-mount
	// beyond the runner dir and the cache paths.
	AllowedBinds []string `toml:"allowed_binds"`
	// PersistentNames are path.Match globs on container names. A job that
	// creates a container with a matching name gets one that outlives the
	// runner and stays reachable from every runner of this instance.
	PersistentNames []string `toml:"persistent_names"`
	// AllowedImages are path.Match globs on image refs. A repo may pick its
	// runner image in .github/runner-warden.yml only when the image matches
	// one; empty disables repo-chosen images.
	AllowedImages []string `toml:"allowed_images"`
	// SSHKeyFile is the key used to reach [[linux.host]] machines; default
	// windows.ssh_key_file.
	SSHKeyFile string `toml:"ssh_key_file"`
	// Builds are runner images runner-warden builds itself: the runner image
	// plus apt packages. A [[cost]] image naming one gets it, on this host
	// and on every [[linux.host]].
	Builds []LinuxBuild `toml:"build"`
	// Hosts are separate Linux machines (or WSL distros) running Docker and
	// the runner-warden binary. Jobs overflow to them when this host's budget
	// is full; they use none of this host's memory or CPU.
	Hosts []LinuxHost `toml:"host"`
}

// LinuxBuild is a runner image built FROM the default runner image with extra
// packages.
type LinuxBuild struct {
	Name     string   `toml:"name"`
	Packages []string `toml:"packages"` // apt package names, optionally name=version
}

// RunnerImage is the default runner image: Image, or the tag runner-warden
// builds from Base or Dockerfile.
func (l Linux) RunnerImage() string {
	if tag, _ := l.ownImage(); tag != "" {
		return tag
	}
	return l.Image
}

// SetRunnerImage names the default runner image one of the three ways and
// clears the other two. dockerfileText, when given, stands for the file's
// contents until the file is written (setup shows its plan first).
func (l *Linux) SetRunnerImage(image, base, dockerfile, dockerfileText string) {
	l.Image, l.Base, l.Dockerfile = image, base, dockerfile
	l.dockerfileText, l.dockerfileErr = dockerfileText, nil
}

// RunnerImageSource is what the config names the default runner image by:
// the image, the base or the Dockerfile path.
func (l Linux) RunnerImageSource() string {
	switch {
	case l.Dockerfile != "":
		return "built from " + l.Dockerfile
	case l.Base != "":
		return l.Base + " with the runner added"
	}
	return l.Image
}

// ownImage renders the default runner image runner-warden builds itself, from
// Base or Dockerfile; "" when Image names a ready one. The tag changes with
// the Dockerfile, so an edit means a fresh build.
func (l Linux) ownImage() (tag, dockerfile string) {
	var name string
	switch {
	case l.Dockerfile != "":
		name, dockerfile = "dockerfile", l.dockerfileText
	case l.Base != "":
		name, dockerfile = "base", l.baseDockerfile()
	default:
		return "", ""
	}
	sum := sha256.Sum256([]byte(dockerfile))
	return "runner-warden-image/" + name + ":" + hex.EncodeToString(sum[:6]), dockerfile
}

// baseDockerfile adds the Actions runner to Base, the way GitHub's own runner
// image is laid out: a runner user with passwordless sudo and the runner in
// /home/runner. Debian and Ubuntu only: GitHub's dependency installer and the
// packages below are apt's.
func (l Linux) baseDockerfile() string {
	uid := l.RunnerUID
	if uid == 0 {
		uid = 1001
	}
	return "FROM " + l.Base + "\nUSER root\n" +
		"ARG RUNNER_VERSION=" + strings.TrimPrefix(l.RunnerVersion, "v") + "\n" +
		`RUN set -eu; \
    command -v apt-get >/dev/null || { echo "runner-warden: linux.base must be a Debian or Ubuntu image"; exit 1; }; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl git sudo tar util-linux; \
    id runner >/dev/null 2>&1 || useradd -m -u ` + strconv.Itoa(uid) + ` -s /bin/bash runner; \
    echo "runner ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/runner; \
    v="$RUNNER_VERSION"; \
    if [ -z "$v" ]; then \
      v="$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/actions/runner/releases/latest)"; \
      v="${v##*/v}"; \
    fi; \
    case "$(dpkg --print-architecture)" in amd64) a=x64 ;; arm64) a=arm64 ;; *) echo "runner-warden: unsupported architecture"; exit 1 ;; esac; \
    mkdir -p /home/runner; cd /home/runner; \
    curl -fsSL "https://github.com/actions/runner/releases/download/v$v/actions-runner-linux-$a-$v.tar.gz" | tar -xz; \
    ./bin/installdependencies.sh; \
    chown -R runner:runner /home/runner; \
    rm -rf /var/lib/apt/lists/*
USER runner
WORKDIR /home/runner
`
}

// BuiltImages maps every image runner-warden builds itself to its Dockerfile.
func (l Linux) BuiltImages() map[string]string {
	out := map[string]string{}
	if tag, df := l.ownImage(); tag != "" {
		out[tag] = df
	}
	for _, b := range l.Builds {
		tag, df := l.build(b)
		out[tag] = df
	}
	return out
}

// ResolveImage turns a build name into its image tag; other refs pass.
func (l Linux) ResolveImage(ref string) string {
	for _, b := range l.Builds {
		if b.Name == ref {
			tag, _ := l.build(b)
			return tag
		}
	}
	return ref
}

// build renders a build's Dockerfile and its tag, which changes with the
// base image or the packages, so an edit means a fresh build.
func (l Linux) build(b LinuxBuild) (tag, dockerfile string) {
	pkgs := slices.Clone(b.Packages)
	slices.Sort(pkgs)
	dockerfile = "FROM " + l.RunnerImage() + "\nUSER root\n" +
		"RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends " +
		strings.Join(pkgs, " ") + " && rm -rf /var/lib/apt/lists/*\n"
	sum := sha256.Sum256([]byte(dockerfile))
	return "runner-warden-build/" + b.Name + ":" + hex.EncodeToString(sum[:6]), dockerfile
}

// WindowsPackage is software runner-warden keeps installed on every Windows
// VM and host, through winget.
type WindowsPackage struct {
	ID       string `toml:"id"`       // winget package id; with URL, a name for logs
	Override string `toml:"override"` // installer arguments (winget --override), e.g. VS workloads

	// URL installs without winget, which a non-interactive session often
	// cannot start: the installer (.exe or .msi) is downloaded, checked
	// against SHA256 and run with Args, unless Check exists.
	URL    string `toml:"url"`
	SHA256 string `toml:"sha256"`
	Args   string `toml:"args"`
	// Check is a path that exists once the package is installed; %VARS% are
	// expanded for the SSH user, e.g. "%USERPROFILE%\\.cargo\\bin\\rustup.exe".
	Check string `toml:"check"`
	// Name is what a repo's tools.windows calls it; default ID.
	Name string `toml:"name"`
	// OnDemand installs it only on machines whose jobs' repos name it,
	// not on every VM and host.
	OnDemand bool `toml:"on_demand"`
}

// RepoName is the name a repo's tools.windows uses for the package.
func (p WindowsPackage) RepoName() string {
	if p.Name != "" {
		return p.Name
	}
	return p.ID
}

// MacPackage is a tool a [[macos.host]]'s guest gets before a job: Script
// runs (zsh -l -e, as the guest user) when Check does not exist.
type MacPackage struct {
	Name     string `toml:"name"`      // what a repo's tools.macos calls it
	Check    string `toml:"check"`     // a path in the guest; a leading ~/ is the guest user's home
	Script   string `toml:"script"`    // installs it
	OnDemand bool   `toml:"on_demand"` // only for jobs whose repo names it
}

// Direct reports whether the package is downloaded rather than installed
// through winget.
func (p WindowsPackage) Direct() bool { return p.URL != "" }

// LinuxHost is a Linux machine runner-warden drives over SSH: each operation
// runs "<exec> <binary> agent" with a JSON request on stdin. The daemon
// installs its own binary at Binary when it is missing or another version.
type LinuxHost struct {
	Name    string `toml:"name"`
	Address string `toml:"address"`  // host or host:port (default port 22)
	SSHUser string `toml:"ssh_user"` // default root
	// Exec prefixes every command so it runs as root on the Linux side;
	// default "sudo -n". For WSL behind Windows OpenSSH: "wsl -d Ubuntu -u
	// root --".
	Exec   string `toml:"exec"`
	Binary string `toml:"binary"` // default /usr/local/bin/runner-warden
	// MaxConcurrent caps jobs at once; no cap when MemoryBudget is set. With
	// neither set the host sizes itself: one job per logical CPU and its
	// memory less 15% (at least 2 GiB), as its agent reports them.
	MaxConcurrent int `toml:"max_concurrent"`
	// MemoryBudget is the memory jobs may use on the host: it takes as many
	// jobs as fit by their memory cost ([[cost]] mem, else learned peaks,
	// else default_job_mem, plus runner_overhead). 0 = not checked.
	MemoryBudget Size `toml:"memory_budget"`
	// KeepFree is memory runner-warden leaves for the machine's own use: jobs
	// get the rest of what the host reports. Not with memory_budget.
	KeepFree Size     `toml:"keep_free"`
	Targets  []string `toml:"targets"` // owners or owner/repo; ["*"] for any
}

// SSHAddr is the host's address with the port filled in.
func (h LinuxHost) SSHAddr() string {
	if _, _, err := net.SplitHostPort(h.Address); err == nil {
		return h.Address
	}
	return net.JoinHostPort(h.Address, "22")
}

// Serves reports whether the host may run jobs for a target.
func (h LinuxHost) Serves(t core.Target) bool {
	return WindowsVM{Targets: h.Targets}.Serves(t)
}

// SharedMachine is one physical machine behind several host entries. Its
// hosts run at most MaxConcurrent jobs together; each host's own limits
// (max_concurrent, memory_budget) still apply. When more than one of them has
// jobs waiting, the one with the most waiting takes the next free slot (a tie
// goes to a Windows host), and every host with waiting jobs keeps at least
// one slot.
type SharedMachine struct {
	Name          string   `toml:"name"`
	MaxConcurrent int      `toml:"max_concurrent"` // jobs at once across Hosts
	Hosts         []string `toml:"hosts"`          // [[linux.host]] and [[windows.host]] names
}

// Windows configures the Windows VM backend.
type Windows struct {
	Enabled       bool   `toml:"enabled"`
	MaxConcurrent int    `toml:"max_concurrent"` // licences; required when enabled
	Image         string `toml:"image"`          // dockurr/windows
	SSHUser       string `toml:"ssh_user"`
	SSHKeyFile    string `toml:"ssh_key_file"`
	RunnerDir     string `toml:"runner_dir"` // inside the guest
	WorkDir       string `toml:"work_dir"`   // inside the guest, wiped per job
	// KeepWork keeps the runner's work folder (the checkouts) between jobs,
	// at <work_dir>\_work, so a job that asks for it (checkout's
	// `clean: false`) builds on the last run's output. Off by default.
	KeepWork      bool        `toml:"keep_work"`
	RunnerVersion string      `toml:"runner_version"`
	TaskLogon     string      `toml:"task_logon"` // Interactive (default) or S4U
	IdleTTL       Duration    `toml:"idle_ttl"`
	VMs           []WindowsVM `toml:"vm"`
	// Hosts are separate Windows machines reached over SSH. They are always
	// on, use none of this host's memory or CPU and no licence of
	// max_concurrent; each runs one job at a time.
	Hosts []WindowsHost `toml:"host"`
	// Packages are installed (when missing) on every VM and host.
	Packages []WindowsPackage `toml:"package"`
}

// WindowsHost is a Windows machine runner-warden drives over SSH.
type WindowsHost struct {
	Name      string   `toml:"name"`
	Address   string   `toml:"address"`    // host or host:port (default port 22)
	SSHUser   string   `toml:"ssh_user"`   // default windows.ssh_user
	TaskLogon string   `toml:"task_logon"` // default windows.task_logon
	Targets   []string `toml:"targets"`    // as for [[windows.vm]]
	// MaxConcurrent is how many jobs run on the host at once (default 1),
	// each with its own runner install and work dir.
	MaxConcurrent int `toml:"max_concurrent"`
	// CPUs is how many logical CPUs the host's jobs may use, all of them
	// together. 0 = every CPU.
	CPUs int `toml:"cpus"`
}

// SSHAddr is the host's address with the port filled in.
func (h WindowsHost) SSHAddr() string {
	if _, _, err := net.SplitHostPort(h.Address); err == nil {
		return h.Address
	}
	return net.JoinHostPort(h.Address, "22")
}

// Members returns every VM and host as WindowsVMs, VMs first. A host has
// Remote set and no container or memory; its CPUs limit what its jobs use.
func (w Windows) Members() []WindowsVM {
	out := append([]WindowsVM(nil), w.VMs...)
	for _, h := range w.Hosts {
		out = append(out, WindowsVM{
			Name: h.Name, Targets: h.Targets, Remote: h.SSHAddr(),
			SSHUser: h.SSHUser, TaskLogon: h.TaskLogon, Slots: max(h.MaxConcurrent, 1), CPUs: h.CPUs,
		})
	}
	return out
}

// WindowsVM is one dockurr/windows VM. Each runs one job at a time.
type WindowsVM struct {
	Name       string   `toml:"name"`
	StorageDir string   `toml:"storage_dir"` // VM disk + state (mounted at /storage)
	OEMDir     string   `toml:"oem_dir"`     // first-boot scripts (mounted at /oem)
	Mem        Size     `toml:"mem"`
	CPUs       int      `toml:"cpus"`
	DiskSize   string   `toml:"disk_size"`
	Version    string   `toml:"version"`  // dockurr VERSION, e.g. "11"
	SSHPort    int      `toml:"ssh_port"` // bound to 127.0.0.1 only
	Targets    []string `toml:"targets"`  // owner or owner/repo; "*" = any (required: jobs share a persistent VM)

	// Set by Members for a [[windows.host]], never read from the file.
	Remote    string `toml:"-"` // SSH address of a separate machine
	SSHUser   string `toml:"-"` // overrides windows.ssh_user
	TaskLogon string `toml:"-"` // overrides windows.task_logon
	Slots     int    `toml:"-"` // jobs at once on a host; a VM runs one
}

// JobSlots is how many jobs the member runs at once.
func (v WindowsVM) JobSlots() int { return max(v.Slots, 1) }

// IsRemote reports a [[windows.host]] member.
func (v WindowsVM) IsRemote() bool { return v.Remote != "" }

// Container is the Docker container name of a VM.
func (v WindowsVM) Container(instance string) string { return instance + "-win-" + v.Name }

// Serves reports whether the VM may run jobs for a target. An entry starting
// with "!" excludes that owner or owner/repo, whatever the other entries say.
func (v WindowsVM) Serves(t core.Target) bool {
	serves := false
	for _, s := range v.Targets {
		s, not := strings.CutPrefix(s, "!")
		if s == "*" || s == t.Owner || s == t.String() {
			if not {
				return false
			}
			serves = true
		}
	}
	return serves
}

// MacOS configures macOS runners in tart VMs on separate Macs.
type MacOS struct {
	Enabled       bool      `toml:"enabled"`
	SSHKeyFile    string    `toml:"ssh_key_file"`   // default windows.ssh_key_file
	RunnerVersion string    `toml:"runner_version"` // default: latest actions/runner release
	Hosts         []MacHost `toml:"host"`
	// Setup is a script run in each host's guest as its user, with zsh as a
	// login shell and -e, whenever the guest has not run this exact script
	// (a new VM, or an edited script). Write it to be safe to run again.
	Setup string `toml:"setup"`
	// Packages are installed in each guest before a job when missing:
	// every one, or with on_demand only those the job's repo names.
	Packages []MacPackage `toml:"package"`
}

// MacSetupEnd ends the heredoc that carries macos.setup into the guest; the
// script must not hold it as a line of its own.
const MacSetupEnd = "RW_MACOS_SETUP_END"

// maxMacSetup bounds macos.setup.
const maxMacSetup = 64 << 10

// MacHost is a Mac runner-warden drives over SSH. Its tart VM stays running
// (keep it up with a launchd agent); each job gets a fresh JIT runner inside
// it, started as a launchd job in the guest's GUI session.
type MacHost struct {
	Name     string   `toml:"name"`
	Address  string   `toml:"address"`   // host or host:port (default port 22)
	SSHUser  string   `toml:"ssh_user"`  // the user that owns the tart VM
	VM       string   `toml:"vm"`        // tart VM name
	Tart     string   `toml:"tart"`      // default /opt/homebrew/bin/tart
	GuestUID int      `toml:"guest_uid"` // the guest user's uid; default 501
	Targets  []string `toml:"targets"`   // owners or owner/repo; ["*"] for any
	// MaxConcurrent is how many jobs run in the VM at once (default 1). They
	// share the guest user's home, login keychain and tool cache.
	MaxConcurrent int `toml:"max_concurrent"`

	// ToolCacheMax is the budget of the guest's shared tool cache (_tool):
	// once it is exceeded, the least recently used tool versions are removed
	// between jobs until it is at ToolCacheTarget (default 80% of the max).
	// 0 keeps every tool.
	ToolCacheMax    Size `toml:"tool_cache_max"`
	ToolCacheTarget Size `toml:"tool_cache_target"`
	// ToolCachePinned are tools ("flutter") or tool versions
	// ("flutter/custom-*", shell patterns) that are never removed.
	ToolCachePinned []string `toml:"tool_cache_pinned"`
	// MinGuestFree and MinHostFree are the free space the guest's disk and
	// the Mac's tart disk need before a job is accepted (defaults 10GiB and
	// 20GiB). Below them, idle cleanup runs; if space stays low the host
	// takes no jobs until it recovers.
	MinGuestFree Size `toml:"min_guest_free"`
	MinHostFree  Size `toml:"min_host_free"`
}

// SSHAddr is the host's address with the port filled in.
func (h MacHost) SSHAddr() string {
	if _, _, err := net.SplitHostPort(h.Address); err == nil {
		return h.Address
	}
	return net.JoinHostPort(h.Address, "22")
}

// JobSlots is how many jobs the host runs at once.
func (h MacHost) JobSlots() int { return max(h.MaxConcurrent, 1) }

// Serves reports whether the host may run jobs for a target.
func (h MacHost) Serves(t core.Target) bool { return WindowsVM{Targets: h.Targets}.Serves(t) }

// Hang configures hung-job detection.
type Hang struct {
	Idle        Duration `toml:"idle"`
	MaxDuration Duration `toml:"max_duration"`
	NeverJob    Duration `toml:"never_job"`
	Grace       Duration `toml:"grace"`
	RerunOnLoss bool     `toml:"rerun_on_runner_loss"`
}

// Stale configures cancelling stale runs.
type Stale struct {
	CancelClosedPRs     bool     `toml:"cancel_closed_prs"`
	CancelDeletedBranch bool     `toml:"cancel_deleted_branches"`
	Interval            Duration `toml:"interval"`
}

// AutoCache keeps the tool cache and package-manager caches of Linux jobs on
// the machine, so setup-* actions and restores are warm without [[cache]]
// entries. Scope decides who shares one: "repo" (each repo its own, the
// default), "org" (every repo of an owner: warmer, but they must trust each
// other) or "off". The least recently used are removed past MaxSize.
type AutoCache struct {
	Scope   string `toml:"scope"`
	MaxSize Size   `toml:"max_size"`
}

// On reports whether automatic caches are in use.
func (a AutoCache) On() bool { return a.Scope != "off" }

// ImageGC configures image garbage collection.
type ImageGC struct {
	HighWatermark int      `toml:"high_watermark_percent"`
	Interval      Duration `toml:"interval"`
	UnusedFor     Duration `toml:"unused_for"`
}

// VolumeGC configures removing Docker volumes that no container uses, in the
// image GC pass. Off unless Enabled: it also removes volumes runner-warden did
// not create (most of what jobs leave behind carries no label).
type VolumeGC struct {
	Enabled bool     `toml:"enabled"`
	MinAge  Duration `toml:"min_age"`
	Keep    []string `toml:"keep"`    // path.Match globs on volume names never removed
	DryRun  bool     `toml:"dry_run"` // log what would be removed, remove nothing
}

// Cache is a host directory shared with jobs.
type Cache struct {
	Name          string `toml:"name"`
	HostPath      string `toml:"host_path"`
	ContainerPath string `toml:"container_path"`
	Env           string `toml:"env"`
	Mode          string `toml:"mode"` // shared | pooled
	UID           int    `toml:"uid"`
	GID           int    `toml:"gid"`
	DirMode       string `toml:"dir_mode"` // e.g. "2775"
}

// Cost assigns resources to jobs matching a glob over
// "owner/repo/workflow-file/job-name" (path.Match syntax per segment).
type Cost struct {
	Match       string   `toml:"match"`
	Mem         Size     `toml:"mem"`
	PinnedCores int      `toml:"pinned_cores"`
	CPUs        float64  `toml:"cpus"` // shared logical CPUs, 0 = default_job_cpus
	Devices     []string `toml:"devices"`
	// Image replaces the runner image for matching jobs (Linux). It must be
	// built FROM the default runner image.
	Image string `toml:"image"`
	// Local keeps matching jobs on this host, never on a [[linux.host]]
	// (jobs with devices or pinned cores always stay).
	Local bool `toml:"local"`
	// Machine runs matching jobs only on this machine, waiting for it when
	// it is busy: a [[linux.host]], [[macos.host]], [[windows.vm]] or
	// [[windows.host]] name, or "local" for this host.
	Machine string `toml:"machine"`
	// MaxConcurrent caps how many matching jobs have a runner at once, on
	// every machine together; 0 = no cap. Extra matching jobs wait in the
	// queue, so a pinned rule cannot take every slot of its machine.
	MaxConcurrent int `toml:"max_concurrent"`
}

// Target is an org or repo that runners serve.
type Target struct {
	Org         string   `toml:"org"`
	Repo        string   `toml:"repo"` // owner/name
	RunnerGroup string   `toml:"runner_group"`
	OS          []string `toml:"os"`
	Weight      int      `toml:"weight"`
	Max         int      `toml:"max"`
}

// Core converts a config target into a core.Target.
func (t Target) Core() core.Target {
	if t.Org != "" {
		return core.Target{Owner: t.Org, RunnerGroup: t.RunnerGroup}
	}
	owner, repo, _ := strings.Cut(t.Repo, "/")
	return core.Target{Owner: owner, Repo: repo}
}

// OSes returns the target's operating systems (default linux).
func (t Target) OSes() []core.OS {
	if len(t.OS) == 0 {
		return []core.OS{core.Linux}
	}
	out := make([]core.OS, len(t.OS))
	for i, s := range t.OS {
		out[i] = core.OS(s)
	}
	return out
}

// Default paths.
const (
	EtcDir   = "/etc/runner-warden"
	StateDir = "/var/lib/runner-warden"
	CacheDir = "/var/cache/runner-warden"
	RunDir   = "/run/runner-warden"
)

// Path returns the default config path for an instance.
func Path(instance string) string { return filepath.Join(EtcDir, instance, "config.toml") }

// SocketPath is the control socket of an instance.
func SocketPath(instance string) string { return filepath.Join(RunDir, instance+".sock") }

// Load reads, defaults and validates a config file.
func Load(file string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(file, &c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("unknown config keys: %v", und)
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Save writes the config atomically with 0640 permissions.
func (c *Config) Save(file string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return err
	}
	tmp := file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640) //nolint:gosec // group-readable on purpose so the service group can read the config
	if err != nil {
		return err
	}
	if err := toml.NewEncoder(f).Encode(c); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// DefaultControlGroup owns the control socket unless control_group says
// otherwise.
const DefaultControlGroup = "runner-warden"

// ApplyDefaults fills every unset field. Prefix has no default.
func (c *Config) ApplyDefaults() {
	if c.SchemaVersion == 0 {
		c.SchemaVersion = SchemaVersion
	}
	if c.Instance == "" {
		c.Instance = c.Prefix
	}
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	defSize := func(s *Size, v int64) {
		if *s == 0 {
			*s = Size(v)
		}
	}
	defDur := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
	def(&c.StateDir, filepath.Join(StateDir, c.Instance))
	def(&c.ControlGroup, DefaultControlGroup)
	def(&c.CacheDir, filepath.Join(CacheDir, c.Instance))
	def(&c.LogLevel, "info")
	def(&c.GitHub.TokenFile, filepath.Join(EtcDir, c.Instance, "token"))
	def(&c.GitHub.Registry, RegistryToken)

	defSize(&c.Limits.DefaultJobMem, 2*units.GiB)
	defSize(&c.Limits.LightThreshold, 1*units.GiB)
	defSize(&c.Limits.RunnerOverhead, 300*units.MiB)
	defSize(&c.Limits.SwapMax, 2*units.GiB)
	defDur(&c.Limits.HoldMax, 30*time.Minute)
	defDur(&c.Limits.ReserveAfter, 5*time.Minute)
	defDur(&c.Limits.HolGrace, 2*time.Minute)
	if c.Limits.Lanes == 0 {
		c.Limits.Lanes = 4
	}
	if c.Limits.MaxParked == 0 {
		c.Limits.MaxParked = 4
	}
	defDur(&c.Limits.AdmissionTimeout, 40*time.Minute)
	if c.Limits.DefaultJobCPUs == 0 {
		c.Limits.DefaultJobCPUs = 2
	}
	if c.Limits.CPUOvercommit == 0 {
		c.Limits.CPUOvercommit = 1
	}

	if c.Linux.Base == "" && c.Linux.Dockerfile == "" {
		def(&c.Linux.Image, DefaultLinuxImage)
	}
	if c.Linux.Dockerfile != "" && c.Linux.dockerfileText == "" {
		b, err := os.ReadFile(c.Linux.Dockerfile)
		c.Linux.dockerfileText, c.Linux.dockerfileErr = string(b), err
	}
	def(&c.Linux.DockerSocket, "/var/run/docker.sock")
	if c.Linux.RunnerUID == 0 {
		c.Linux.RunnerUID = 1001
	}
	if c.Linux.OOMScoreAdj == 0 {
		c.Linux.OOMScoreAdj = 500
	}

	for i := range c.Sessions {
		if c.Sessions[i].ProtectScore == 0 {
			c.Sessions[i].ProtectScore = -600
		}
	}

	def(&c.Windows.Image, "dockurr/windows")
	def(&c.Windows.SSHUser, "runner")
	def(&c.Windows.SSHKeyFile, filepath.Join(c.StateDir, "windows", "id_ed25519"))
	def(&c.Linux.SSHKeyFile, c.Windows.SSHKeyFile)
	def(&c.MacOS.SSHKeyFile, c.Windows.SSHKeyFile)
	for i := range c.MacOS.Hosts {
		h := &c.MacOS.Hosts[i]
		def(&h.Tart, "/opt/homebrew/bin/tart")
		if h.GuestUID == 0 {
			h.GuestUID = 501
		}
		if h.ToolCacheTarget == 0 {
			h.ToolCacheTarget = h.ToolCacheMax / 5 * 4
		}
		defSize(&h.MinGuestFree, 10*units.GiB)
		defSize(&h.MinHostFree, 20*units.GiB)
	}
	for i := range c.Linux.Hosts {
		h := &c.Linux.Hosts[i]
		def(&h.SSHUser, "root")
		def(&h.Exec, "sudo -n")
		def(&h.Binary, "/usr/local/bin/runner-warden")
	}
	def(&c.Windows.RunnerDir, `C:\actions-runner`)
	def(&c.Windows.WorkDir, `C:\rw`)
	defDur(&c.Windows.IdleTTL, 15*time.Minute)
	for i := range c.Windows.VMs {
		v := &c.Windows.VMs[i]
		def(&v.StorageDir, filepath.Join(c.StateDir, "windows", v.Name, "storage"))
		def(&v.OEMDir, filepath.Join(c.StateDir, "windows", v.Name, "oem"))
		defSize(&v.Mem, 8*units.GiB)
		if v.CPUs == 0 {
			v.CPUs = 4
		}
		def(&v.DiskSize, "96G")
		def(&v.Version, "11")
		if v.SSHPort == 0 {
			v.SSHPort = 2222 + i
		}
	}

	defDur(&c.Hang.Idle, 30*time.Minute)
	defDur(&c.Hang.MaxDuration, 6*time.Hour)
	defDur(&c.Hang.NeverJob, 10*time.Minute)
	defDur(&c.Hang.Grace, 3*time.Minute)

	defDur(&c.Stale.Interval, 2*time.Minute)

	def(&c.AutoCache.Scope, "repo")
	defSize(&c.AutoCache.MaxSize, 50*units.GiB)
	if c.ImageGC.HighWatermark == 0 {
		c.ImageGC.HighWatermark = 85
	}
	defDur(&c.ImageGC.Interval, 20*time.Hour)
	defDur(&c.ImageGC.UnusedFor, 24*time.Hour)
	defDur(&c.VolumeGC.MinAge, 24*time.Hour)

	for i := range c.Caches {
		if c.Caches[i].Mode == "" {
			c.Caches[i].Mode = "shared"
		}
		if c.Caches[i].ContainerPath == "" {
			c.Caches[i].ContainerPath = c.Caches[i].HostPath
		}
		if c.Caches[i].UID == 0 {
			c.Caches[i].UID = c.Linux.RunnerUID
			c.Caches[i].GID = c.Linux.RunnerUID
		}
		def(&c.Caches[i].DirMode, "2775")
	}
	for i := range c.Targets {
		if c.Targets[i].Weight == 0 {
			c.Targets[i].Weight = 1
		}
	}
}

// Validate reports every problem found, joined.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.SchemaVersion > SchemaVersion {
		add("schema_version %d is newer than this binary (%d)", c.SchemaVersion, SchemaVersion)
	}
	if err := naming.ValidatePrefix(c.Prefix); err != nil {
		add("prefix: %w", err)
	}
	switch c.Cloud.Actions {
	case "", CloudReadOnly, CloudSafe, CloudAll:
	default:
		add("cloud.actions %q: want %q, %q or %q", c.Cloud.Actions, CloudReadOnly, CloudSafe, CloudAll)
	}
	if r := c.GitHub.Registry; r != "" && r != RegistryToken && r != RegistryOff {
		add("github.registry %q: want %q or %q", r, RegistryToken, RegistryOff)
	}
	if c.Instance != "" && !regexpSafe(c.Instance) {
		add("instance %q: use lowercase letters, digits and hyphens", c.Instance)
	}
	for _, p := range c.Linux.AllowedBinds {
		if !strings.HasPrefix(p, "/") || path.Clean(p) == "/" {
			add("linux.allowed_binds %q: use an absolute path other than /", p)
		}
	}
	set := 0
	for _, v := range []string{c.Linux.Image, c.Linux.Base, c.Linux.Dockerfile} {
		if v != "" {
			set++
		}
	}
	if set > 1 {
		add("linux: set only one of image, base and dockerfile")
	}
	if c.Linux.Base != "" && !imageRefRe.MatchString(c.Linux.Base) {
		add("linux.base %q is not an image reference", c.Linux.Base)
	}
	if v := c.Linux.RunnerVersion; v != "" && !runnerVersionRe.MatchString(v) {
		add("linux.runner_version %q: use a version such as 2.330.0", v)
	}
	if c.Linux.Dockerfile != "" {
		switch {
		case !filepath.IsAbs(c.Linux.Dockerfile):
			add("linux.dockerfile %q: use an absolute path", c.Linux.Dockerfile)
		case c.Linux.dockerfileErr != nil:
			add("linux.dockerfile: %w", c.Linux.dockerfileErr)
		case !fromLineRe.MatchString(c.Linux.dockerfileText):
			add("linux.dockerfile %q has no FROM line", c.Linux.Dockerfile)
		default:
			if err := dockerfileTrusted(c.Linux.Dockerfile); err != nil {
				add("linux.dockerfile: %w", err)
			}
		}
	}
	for _, p := range c.Linux.AllowedImages {
		if p == "" {
			add("linux.allowed_images: empty pattern")
		} else if _, err := path.Match(p, ""); err != nil {
			add("linux.allowed_images %q: %v", p, err)
		}
	}
	for _, p := range c.Linux.PersistentNames {
		if p == "" {
			add("linux.persistent_names: empty pattern")
		} else if _, err := path.Match(p, ""); err != nil {
			add("linux.persistent_names %q: %v", p, err)
		}
	}
	for _, p := range c.VolumeGC.Keep {
		if p == "" {
			add("volume_gc.keep: empty pattern")
		} else if _, err := path.Match(p, ""); err != nil {
			add("volume_gc.keep %q: %v", p, err)
		}
	}
	if c.VolumeGC.MinAge < 0 {
		add("volume_gc.min_age must not be negative")
	}
	if c.Limits.Lanes < 0 || c.Limits.MaxParked < 0 {
		add("limits.lanes and limits.max_parked must not be negative")
	}
	if c.Limits.MemoryBudget <= 0 {
		add("limits.memory_budget is required")
	}
	if t := c.SessionTotal; t != nil {
		if len(c.Sessions) == 0 {
			add("session_total needs at least one [[sessions]] user")
		}
		check := func(key string, total Size, of func(Session) Size) {
			var own Size
			shared := false
			for _, s := range c.Sessions {
				own += of(s)
				shared = shared || of(s) == 0
			}
			if total < 0 {
				add("session_total.%s must not be negative", key)
			} else if total > 0 && (own > total || shared && own == total) {
				add("session_total.%s is used up by the users' own values", key)
			}
		}
		check("memory_max", t.MemoryMax, func(s Session) Size { return s.MemoryMax })
		check("swap_max", t.SwapMax, func(s Session) Size { return s.SwapMax })
	}
	sessionUsers := map[string]bool{}
	for i, s := range c.Sessions {
		if s.User == "" {
			add("sessions[%d]: user is required", i)
		}
		if sessionUsers[s.User] {
			add("sessions: user %q is listed twice", s.User)
		}
		sessionUsers[s.User] = true
		if s.MemoryMax < 0 || s.SwapMax < 0 {
			add("sessions[%d]: memory_max and swap_max must not be negative", i)
		}
		// -1000 would leave the kernel nothing to kill in a full slice.
		if s.ProtectScore < -999 || s.ProtectScore > -1 {
			add("sessions[%d]: protect_score must be between -999 and -1", i)
		}
		for _, p := range s.Protect {
			if _, err := path.Match(p, ""); err != nil {
				add("sessions[%d]: bad protect pattern %q", i, p)
			}
		}
		if len(s.AuthorizedKeys) > 0 && !s.Restricted {
			add("sessions[%d]: authorized_keys needs restricted = true", i)
		}
		for _, k := range s.AuthorizedKeys {
			// A bare key: no options, no second line.
			isKey := strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") || strings.HasPrefix(k, "sk-")
			if !isKey || strings.ContainsAny(k, "\r\n") {
				add("sessions[%d]: authorized_keys entries must be single-line public keys", i)
			}
		}
	}
	if c.Windows.Enabled && len(c.Windows.VMs) > 0 && c.Windows.MaxConcurrent < 1 {
		add("windows.max_concurrent is required when windows is enabled (number of Windows licences)")
	}
	if c.Windows.Enabled && len(c.Windows.VMs) == 0 && len(c.Windows.Hosts) == 0 {
		add("windows: define at least one [[windows.vm]] or [[windows.host]]")
	}
	vmNames, vmPorts := map[string]bool{}, map[int]bool{}
	for i, v := range c.Windows.VMs {
		if naming.ValidatePrefix(v.Name) != nil {
			add("windows.vm[%d]: name must be lowercase letters, digits and hyphens", i)
		}
		if vmNames[v.Name] || vmPorts[v.SSHPort] {
			add("windows.vm %q: duplicate name or ssh_port", v.Name)
		}
		vmNames[v.Name], vmPorts[v.SSHPort] = true, true
		if len(v.Targets) == 0 {
			add("windows.vm %q: set targets (owners or owner/repo; [\"*\"] for any): jobs share this persistent VM", v.Name)
		}
	}
	for i, h := range c.Windows.Hosts {
		if naming.ValidatePrefix(h.Name) != nil {
			add("windows.host[%d]: name must be lowercase letters, digits and hyphens", i)
		}
		if vmNames[h.Name] {
			add("windows.host %q: name already used by a vm or host", h.Name)
		}
		vmNames[h.Name] = true
		if h.Address == "" || strings.ContainsAny(h.Address, " /@") {
			add("windows.host %q: address must be a host or host:port", h.Name)
		}
		if len(h.Targets) == 0 {
			add("windows.host %q: set targets (owners or owner/repo; [\"*\"] for any)", h.Name)
		}
		if h.MaxConcurrent < 0 || h.MaxConcurrent > 16 {
			add("windows.host %q: max_concurrent must be 1-16", h.Name)
		}
		if h.CPUs < 0 || h.CPUs > 64 {
			add("windows.host %q: cpus must be 1-64 (0 = no limit)", h.Name)
		}
		if h.TaskLogon != "" && h.TaskLogon != "Interactive" && h.TaskLogon != "S4U" {
			add("windows.host %q: task_logon must be Interactive or S4U", h.Name)
		}
	}
	for i, h := range c.Linux.Hosts {
		if naming.ValidatePrefix(h.Name) != nil {
			add("linux.host[%d]: name must be lowercase letters, digits and hyphens", i)
		}
		if vmNames[h.Name] {
			add("linux.host %q: name already used by another host or vm", h.Name)
		}
		vmNames[h.Name] = true
		if !c.Linux.Enabled {
			add("linux.host %q: [linux] must be enabled", h.Name)
		}
		if h.Address == "" || strings.ContainsAny(h.Address, " /@") {
			add("linux.host %q: address must be a host or host:port", h.Name)
		}
		if len(h.Targets) == 0 {
			add("linux.host %q: set targets (owners or owner/repo; [\"*\"] for any)", h.Name)
		}
		if h.MaxConcurrent < 0 {
			add("linux.host %q: max_concurrent must not be negative", h.Name)
		}
		if h.MemoryBudget < 0 {
			add("linux.host %q: memory_budget must not be negative", h.Name)
		}
		if h.KeepFree < 0 {
			add("linux.host %q: keep_free must not be negative", h.Name)
		}
		if h.KeepFree > 0 && h.MemoryBudget > 0 {
			add("linux.host %q: set keep_free or memory_budget, not both", h.Name)
		}
		if !strings.HasPrefix(h.Binary, "/") || strings.ContainsAny(h.Binary, " '\"$`\\") {
			add("linux.host %q: binary must be an absolute path without spaces or quotes", h.Name)
		}
	}
	c.validateShared(add)
	if s := c.AutoCache.Scope; s != "repo" && s != "org" && s != "off" {
		add("auto_cache.scope must be repo, org or off")
	}
	aptRe := regexp.MustCompile(`^[a-z0-9][a-z0-9+.\-]*(=[A-Za-z0-9.+:~\-]+)?$`)
	builds := map[string]bool{}
	for i, b := range c.Linux.Builds {
		if naming.ValidatePrefix(b.Name) != nil || builds[b.Name] {
			add("linux.build[%d]: name must be unique lowercase letters, digits and hyphens", i)
		}
		builds[b.Name] = true
		if len(b.Packages) == 0 {
			add("linux.build %q: list its packages", b.Name)
		}
		for _, p := range b.Packages {
			if !aptRe.MatchString(p) {
				add("linux.build %q: %q is not an apt package name", b.Name, p)
			}
		}
	}
	pkgIDs := map[string]bool{}
	for i, p := range c.Windows.Packages {
		if !shellSafe(p.ID) {
			add("windows.package[%d]: id must be a winget package id (or, with url, a name of letters, digits, '.', '-' and '_')", i)
		}
		if pkgIDs[p.ID] {
			add("windows.package %q: listed twice", p.ID)
		}
		pkgIDs[p.ID] = true
		if p.Name != "" && !shellSafe(p.Name) {
			add("windows.package %q: name must be letters, digits, '.', '-' and '_'", p.ID)
		}
		if n := p.RepoName(); n != p.ID && pkgIDs["name:"+n] {
			add("windows.package %q: name %q is used twice", p.ID, n)
		}
		pkgIDs["name:"+p.RepoName()] = true
		for _, f := range []struct{ name, v string }{{"override", p.Override}, {"args", p.Args}, {"check", p.Check}, {"url", p.URL}} {
			if strings.ContainsAny(f.v, "'`\n\r") {
				add("windows.package %q: %s must not contain quotes or newlines", p.ID, f.name)
			}
		}
		if !p.Direct() {
			if p.SHA256 != "" || p.Args != "" || p.Check != "" {
				add("windows.package %q: sha256, args and check need url", p.ID)
			}
			continue
		}
		if !strings.HasPrefix(p.URL, "https://") || strings.ContainsAny(p.URL, " \t\"") {
			add("windows.package %q: url must be https", p.ID)
		}
		if !sha256Re.MatchString(p.SHA256) {
			add("windows.package %q: sha256 must be the installer's 64-hex SHA-256", p.ID)
		}
		if p.Check == "" || strings.Contains(p.Check, "\"") {
			add("windows.package %q: check must name a path that exists once it is installed", p.ID)
		}
		if p.Override != "" {
			add("windows.package %q: override is for winget; use args with url", p.ID)
		}
	}
	macPkgs := map[string]bool{}
	for i, p := range c.MacOS.Packages {
		if !shellSafe(p.Name) || macPkgs[p.Name] {
			add("macos.package[%d]: name must be unique letters, digits, '.', '-' and '_'", i)
		}
		macPkgs[p.Name] = true
		if p.Check == "" || strings.ContainsAny(p.Check, "'\n\r") {
			add("macos.package %q: check must name a path (no quotes or newlines) that exists once it is installed", p.Name)
		}
		if strings.TrimSpace(p.Script) == "" || len(p.Script) > maxMacSetup {
			add("macos.package %q: script must install it, in at most %d bytes", p.Name, maxMacSetup)
		}
		for _, l := range strings.Split(p.Script, "\n") {
			if strings.TrimSpace(l) == MacSetupEnd {
				add("macos.package %q: script must not hold a line %s", p.Name, MacSetupEnd)
			}
		}
	}
	if len(c.MacOS.Setup) > maxMacSetup {
		add("macos.setup: at most %d bytes", maxMacSetup)
	}
	for _, l := range strings.Split(c.MacOS.Setup, "\n") {
		if strings.TrimSpace(l) == MacSetupEnd {
			add("macos.setup: must not hold a line %s", MacSetupEnd)
		}
	}
	for i, h := range c.MacOS.Hosts {
		if naming.ValidatePrefix(h.Name) != nil {
			add("macos.host[%d]: name must be lowercase letters, digits and hyphens", i)
		}
		if vmNames[h.Name] {
			add("macos.host %q: name already used by another host or vm", h.Name)
		}
		vmNames[h.Name] = true
		if h.Address == "" || strings.ContainsAny(h.Address, " /@") {
			add("macos.host %q: address must be a host or host:port", h.Name)
		}
		if h.SSHUser == "" || !shellSafe(h.SSHUser) {
			add("macos.host %q: ssh_user is required", h.Name)
		}
		if !shellSafe(h.VM) {
			add("macos.host %q: vm must be a tart VM name (letters, digits, - _ .)", h.Name)
		}
		if !strings.HasPrefix(h.Tart, "/") || strings.ContainsAny(h.Tart, " '\"$`\\") {
			add("macos.host %q: tart must be an absolute path without spaces or quotes", h.Name)
		}
		if len(h.Targets) == 0 {
			add("macos.host %q: set targets (owners or owner/repo; [\"*\"] for any)", h.Name)
		}
		if h.MaxConcurrent < 0 || h.MaxConcurrent > 16 {
			add("macos.host %q: max_concurrent must be between 1 and 16", h.Name)
		}
		if h.ToolCacheMax < 0 || h.ToolCacheTarget < 0 || h.ToolCacheTarget > h.ToolCacheMax {
			add("macos.host %q: tool_cache_target must be between 0 and tool_cache_max", h.Name)
		}
		for _, p := range h.ToolCachePinned {
			if _, err := path.Match(p, ""); err != nil || p == "" || strings.Count(p, "/") > 1 {
				add("macos.host %q: tool_cache_pinned %q must be a tool or tool/version pattern", h.Name, p)
			}
		}
	}
	if c.MacOS.Enabled && len(c.MacOS.Hosts) == 0 {
		add("macos: define at least one [[macos.host]]")
	}
	if !c.Linux.Enabled && !c.Windows.Enabled && !c.MacOS.Enabled {
		add("enable at least one of [linux], [windows] or [macos]")
	}
	for i, ca := range c.Caches {
		if ca.Name == "" || ca.HostPath == "" {
			add("cache[%d]: name and host_path are required", i)
		}
		if ca.Mode != "shared" && ca.Mode != "pooled" {
			add("cache %q: mode must be shared or pooled", ca.Name)
		}
		if !filepath.IsAbs(ca.HostPath) || !filepath.IsAbs(ca.ContainerPath) {
			add("cache %q: paths must be absolute", ca.Name)
		}
	}
	for i, co := range c.Costs {
		if strings.Count(co.Match, "/") != 3 {
			add("cost[%d]: match must be owner/repo/workflow/job, got %q", i, co.Match)
		} else if _, err := path.Match(co.Match, ""); err != nil {
			add("cost[%d]: bad pattern %q: %w", i, co.Match, err)
		}
		if co.Mem <= 0 && !co.Local && co.Machine == "" {
			add("cost[%d]: mem is required", i)
		}
		if co.Machine != "" && co.Machine != "local" && !vmNames[co.Machine] {
			add("cost[%d]: machine %q is not a configured host or vm (or \"local\")", i, co.Machine)
		}
		if co.CPUs < 0 {
			add("cost[%d]: cpus must not be negative", i)
		}
		if co.MaxConcurrent < 0 {
			add("cost[%d]: max_concurrent must not be negative", i)
		}
	}
	if c.Limits.DefaultJobCPUs < 0 {
		add("limits.default_job_cpus must not be negative")
	}
	if c.Limits.CPUOvercommit < 1 || c.Limits.CPUOvercommit > 4 {
		add("limits.cpu_overcommit must be between 1 and 4")
	}
	seen := map[string]bool{}
	for i, t := range c.Targets {
		switch {
		case (t.Org == "") == (t.Repo == ""):
			add("target[%d]: set exactly one of org or repo", i)
		case t.Repo != "" && strings.Count(t.Repo, "/") != 1:
			add("target[%d]: repo must be owner/name", i)
		case t.Repo != "" && t.RunnerGroup != "":
			add("target[%d]: runner_group only applies to org targets", i)
		}
		for _, o := range t.OSes() {
			if o != core.Linux && o != core.Windows && o != core.MacOS {
				add("target[%d]: unsupported os %q", i, o)
			}
			if o == core.MacOS && !c.MacOS.Enabled {
				add("target[%d]: macos requested but [macos] is not enabled", i)
			}
			if o == core.Windows && !c.Windows.Enabled {
				add("target[%d]: windows requested but [windows] is not enabled", i)
			}
			if o == core.Linux && !c.Linux.Enabled {
				add("target[%d]: linux requested but [linux] is not enabled", i)
			}
		}
		k := t.Org + t.Repo
		if seen[k] {
			add("target %q listed twice", k)
		}
		seen[k] = true
	}
	return errors.Join(errs...)
}

func regexpSafe(s string) bool { return naming.ValidatePrefix(s) == nil }

// shellSafe reports a non-empty name of letters, digits and - _ . only.
func shellSafe(s string) bool {
	if s == "" {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.'
	})
}

// validateShared checks [[shared_machine]]: a unique name, at least two
// distinct hosts that are [[linux.host]] or [[windows.host]] entries and
// belong to no other shared machine, and a cap that leaves each host a slot.
func (c *Config) validateShared(add func(string, ...any)) {
	hosts := map[string]bool{}
	for _, h := range c.Linux.Hosts {
		hosts[h.Name] = true
	}
	for _, h := range c.Windows.Hosts {
		hosts[h.Name] = true
	}
	names, owner := map[string]bool{}, map[string]string{}
	for i, m := range c.SharedMachines {
		if naming.ValidatePrefix(m.Name) != nil || names[m.Name] {
			add("shared_machine[%d]: name must be unique lowercase letters, digits and hyphens", i)
		}
		names[m.Name] = true
		if len(m.Hosts) < 2 {
			add("shared_machine %q: list at least two hosts", m.Name)
		}
		for _, h := range m.Hosts {
			switch {
			case !hosts[h]:
				add("shared_machine %q: %q is not a [[linux.host]] or [[windows.host]]", m.Name, h)
			case owner[h] != "":
				add("shared_machine %q: host %q is already on shared_machine %q", m.Name, h, owner[h])
			default:
				owner[h] = m.Name
			}
		}
		if m.MaxConcurrent < len(m.Hosts) {
			add("shared_machine %q: max_concurrent must be at least the number of hosts (%d)", m.Name, len(m.Hosts))
		}
	}
}
