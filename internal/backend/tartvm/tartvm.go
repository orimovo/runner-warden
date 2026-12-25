// Package tartvm runs macOS runners in a persistent tart VM on a separate
// Mac, driven over SSH with `tart exec`. Each job gets a fresh JIT runner,
// cloned (APFS clonefile) from a template runner install and started as a
// launchd job in the guest user's GUI session, so it can use the login
// keychain. The runner dir, and with it the work dir, is removed after the
// job; caches elsewhere in the guest stay warm. Its path is a job slot's, the
// same for every job there (slots.go).
// Between jobs the shared tool cache is kept in budget and free space in the
// guest and on the Mac is checked (disk.go).
package tartvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/repair"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// Commander runs a command line on the Mac with stdin (an SSH session).
type Commander interface {
	Command(ctx context.Context, cmd, stdin string) (stdout, stderr string, exit int, err error)
}

// Config describes one Mac and its VM.
type Config struct {
	Name     string // host name in the config
	VM       string // tart VM name
	Tart     string // tart binary on the Mac
	GuestUID int    // guest user owning the GUI session
	Slots    int    // jobs at once in the VM; under 1 means 1
	Instance string
	Prefix   string
	HostID   string
	// RunnerVersion pins actions/runner; "" uses the latest release.
	RunnerVersion string
	Cmd           Commander
	HTTP          *http.Client // release lookups; nil = default
	ReleaseAPI    string       // default the actions/runner latest-release API
	Now           func() time.Time
	Log           *slog.Logger

	// Machine names the Mac (its address), shared by hosts that are VMs on
	// one Mac; SiblingVMs are those other hosts' VMs, which are in use.
	Machine    string
	SiblingVMs []string

	// Disk keeps the guest's tool cache in budget and checks free space;
	// the zero value keeps every tool and checks nothing.
	Disk DiskPolicy
	// Setup is macos.setup: run in the guest before its next job whenever
	// the guest has not run this exact script.
	Setup string
	// Packages is macos.package: installed in the guest before a job when
	// their check path is missing (on_demand ones only for repos naming them).
	Packages []config.MacPackage
	// Guard tracks starting the VM and running macos.setup so a restart
	// waits for them; nil tracks nothing.
	Guard core.OpGuard
}

// Host drives one Mac's VM. It is up once the guest answered and holds a
// template runner of the wanted version.
type Host struct {
	cfg  Config
	log  *slog.Logger
	up   atomic.Bool
	prep sync.Mutex

	verMu   sync.Mutex
	version string

	// maint is held by Start, Cleanup and idle maintenance, so a job never
	// starts while runner dirs or the tool cache are being cleaned up.
	maint sync.Mutex
	busy  atomic.Bool // maintenance running: the slot is held

	rust toolchain.Machines

	stateMu  sync.Mutex
	active   map[string]bool // runners started or adopted and not cleaned up
	disk     core.HostDisk
	checked  time.Time // last periodic check
	trimmed  time.Time // last tool-cache scan
	vmsAt    time.Time // last tart list
	reported map[string]bool

	repairs   *repair.Tracker // self-setup steps, shown in status
	vmStarted time.Time       // when repairVM last started the VM
}

// New builds a Host; it starts down until Probe succeeds.
func New(cfg Config) *Host {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.ReleaseAPI == "" {
		cfg.ReleaseAPI = "https://api.github.com/repos/actions/runner/releases/latest"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	rp := repair.New()
	rp.Now = cfg.Now
	return &Host{cfg: cfg, log: cfg.Log, version: strings.TrimPrefix(cfg.RunnerVersion, "v"),
		active: map[string]bool{}, reported: map[string]bool{}, repairs: rp,
		disk: core.HostDisk{Host: cfg.Name, Machine: cfg.Machine, GuestFree: -1, HostFree: -1, ToolCache: -1, GuestCaches: -1, AbandonedBytes: -1,
			MinGuestFree: cfg.Disk.MinGuestFree, MinHostFree: cfg.Disk.MinHostFree,
			ToolCacheMax: cfg.Disk.ToolCacheMax, ToolTarget: cfg.Disk.ToolCacheTarget}}
}

// Name is the host's configured name.
func (h *Host) Name() string { return h.cfg.Name }

// Up reports the last probe's verdict; it never blocks.
func (h *Host) Up() bool { return h.up.Load() }

// base is the guest dir holding the template and the runners.
const base = `"$HOME/rw/`

func (h *Host) base() string     { return base + h.cfg.Instance + `"` }
func (h *Host) template() string { return base + h.cfg.Instance + `/template"` }
func (h *Host) dir(runner string) string {
	return base + h.cfg.Instance + `/runners/` + runner + `"`
}

// pruneBelowKB is the guest's free space under which Start clears
// rebuildable caches first: a persistent VM keeps every job's DerivedData and
// package caches until its disk fills and checkouts fail.
const pruneBelowKB = 20 << 20

// pruneScript clears rebuildable caches in the guest when it is short of disk.
// The tool cache stays: it holds the SDKs setup-* actions would download again.
// guestCachePaths are the folders pruneScript empties, under the guest
// user's home, for the command log.
var guestCachePaths = []string{"Library/Developer/Xcode/DerivedData", "Library/Developer/Xcode/Archives",
	"Library/Developer/CoreSimulator/Caches", "Library/Caches/Homebrew", "Library/Caches/org.swift.swiftpm",
	"Library/Caches/CocoaPods"}

const pruneScript = `avail=$(df -k /System/Volumes/Data 2>/dev/null | awk 'NR==2{print $4}')
if [ -n "$avail" ] && [ "$avail" -lt ` + "PRUNE_KB" + ` ]; then
  H=$(eval echo ~)
  rm -rf "$H/Library/Developer/Xcode/DerivedData/"* "$H/Library/Developer/Xcode/Archives/"* \
    "$H/Library/Developer/CoreSimulator/Caches/"* "$H/Library/Caches/Homebrew/"* \
    "$H/Library/Caches/org.swift.swiftpm/"* "$H/Library/Caches/CocoaPods/"* 2>/dev/null || true
  xcrun simctl delete unavailable >/dev/null 2>&1 || true
  echo "pruned guest caches: $avail KiB free before, $(df -k /System/Volumes/Data | awk 'NR==2{print $4}') KiB after"
fi
`

// tools is the tool cache shared by every job (setup-* actions, kept SDKs):
// the runner dir, and its default _work/_tool, go after each job.
func (h *Host) tools() string { return base + h.cfg.Instance + `/_tool"` }

func (h *Host) label(runner string) string { return "rw." + h.cfg.Instance + "." + runner }
func (h *Host) domain() string             { return "gui/" + strconv.Itoa(h.cfg.GuestUID) }

// guest runs a POSIX sh script in the VM; stdin carries it (and any secret).
func (h *Host) guest(ctx context.Context, script string) (string, error) {
	out, errs, code, err := h.cfg.Cmd.Command(ctx, h.cfg.Tart+" exec -i "+h.cfg.VM+" /bin/sh -s", "set -u\n"+script)
	if err != nil {
		return out, fmt.Errorf("mac host %s: %w", h.cfg.Name, err)
	}
	if code != 0 {
		return out, fmt.Errorf("mac host %s: guest exit %d: %s", h.cfg.Name, code, tail(errs+out))
	}
	return out, nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[len(s)-300:]
	}
	return s
}

// Probe checks the guest, fixes clock drift (a Mac that slept leaves the
// guest behind, and the runner's token then looks expired) and makes sure the
// template runner is the wanted version. It sets Up.
func (h *Host) Probe(ctx context.Context) error {
	h.prep.Lock()
	defer h.prep.Unlock()
	err := h.probe(ctx)
	was := h.up.Swap(err == nil)
	if err != nil {
		h.repairVM(ctx)
	} else if _, ok := h.repairs.Get(h.cfg.Name, stepVM); ok {
		h.repairs.Done(h.cfg.Name, core.MacOS, stepVM, nil) // the guest answers, so an earlier failure is over
	}
	if err == nil && h.maint.TryLock() {
		h.periodic(ctx)
		h.maint.Unlock()
	}
	switch {
	case err != nil && was:
		h.log.Warn("mac host down", "host", h.cfg.Name, "error", err.Error())
	case err != nil:
		h.log.Debug("mac host unavailable", "host", h.cfg.Name, "error", err.Error())
	case !was:
		h.log.Info("mac host up", "host", h.cfg.Name)
	}
	return err
}

// clockSkew is how far the guest clock may drift before it is synced.
const clockSkew = 30 * time.Second

func (h *Host) probe(ctx context.Context) error {
	out, err := h.guest(ctx, `date -u +%s; uname -m
T=`+h.template()+`
[ -x "$T/bin/Runner.Listener" ] && "$T/bin/Runner.Listener" --version || echo none`)
	if err != nil {
		return err
	}
	f := strings.Fields(out)
	if len(f) < 3 {
		return fmt.Errorf("mac host %s: unexpected probe output %q", h.cfg.Name, tail(out))
	}
	if t, err := strconv.ParseInt(f[0], 10, 64); err == nil {
		if skew := h.cfg.Now().Sub(time.Unix(t, 0)); skew > clockSkew || skew < -clockSkew {
			h.log.Info("syncing mac guest clock", "host", h.cfg.Name, "skew", skew.String())
			if _, err := h.guest(ctx, "sudo -n sntp -sS time.apple.com >/dev/null"); err != nil {
				h.log.Warn("mac guest clock sync failed", "host", h.cfg.Name, "error", err.Error())
			}
		}
	}
	want, err := h.runnerVersion(ctx)
	if err != nil {
		return err
	}
	if f[2] == want {
		return nil
	}
	arch := "osx-arm64"
	if f[1] == "x86_64" {
		arch = "osx-x64"
	}
	h.log.Info("installing runner template on mac host", "host", h.cfg.Name, "version", want)
	url := fmt.Sprintf("https://github.com/actions/runner/releases/download/v%s/actions-runner-%s-%s.tar.gz", want, arch, want)
	_, err = h.guest(ctx, `set -e
T=`+h.template()+`
rm -rf "$T.new" && mkdir -p "$T.new"
curl -fsSL "`+url+`" | tar -xz -C "$T.new"
rm -rf "$T" && mv "$T.new" "$T"
"$T/bin/Runner.Listener" --version`)
	return err
}

func (h *Host) runnerVersion(ctx context.Context) (string, error) {
	h.verMu.Lock()
	defer h.verMu.Unlock()
	if h.version != "" {
		return h.version, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.cfg.ReleaseAPI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := h.cfg.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("runner release lookup: status %d", resp.StatusCode)
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	v := strings.TrimPrefix(strings.TrimSpace(rel.Tag), "v")
	if v == "" {
		return "", errors.New("runner release lookup: no tag")
	}
	h.version = v
	return v, nil
}

// Caps implements core.Backend.
func (h *Host) Caps() core.Caps { return core.Caps{OS: core.MacOS, MaxConcurrent: max(h.cfg.Slots, 1)} }

// Prepare implements core.Backend.
func (h *Host) Prepare(ctx context.Context) error { return h.Probe(ctx) }

var errBadRunner = errors.New("tartvm: invalid runner name")

func (h *Host) valid(n string) bool { return naming.ValidRunnerName(h.cfg.Prefix, h.cfg.HostID, n) }

// runCmd is the launchd job's command: $0 is the runner dir. The JIT config
// is read from a 0600 file and removed before the runner starts.
const runCmd = `cd "$0" || exit 1; J=$(cat .jit); rm -f .jit; exec ./run.sh --jitconfig "$J"`

// cargoHomeScript gives a job its own CARGO_HOME, a copy (an instant APFS clone)
// of the guest user's. Jobs clean the one they use: rust-cache deletes its bin
// before saving, which broke a cargo-nextest another job was running.
const cargoHomeScript = `mkdir -p "$D/cargo"
if [ -d "$HOME/.cargo" ]; then cp -Rc "$HOME/.cargo/." "$D/cargo" 2>/dev/null || cp -R "$HOME/.cargo/." "$D/cargo"; fi
JOBPATH="$D/cargo/bin:$JOBPATH"
`

// Start implements core.Backend.
func (h *Host) Start(ctx context.Context, spec core.RunnerSpec) (core.Handle, error) {
	if !h.valid(spec.Name) || spec.JITConfig == "" || strings.ContainsAny(spec.JITConfig, "'\n") {
		return core.Handle{}, errBadRunner
	}
	if !h.Up() {
		return core.Handle{}, fmt.Errorf("mac host %s is down", h.cfg.Name)
	}
	h.maint.Lock()
	defer h.maint.Unlock()
	if err := h.admit(ctx); err != nil {
		return core.Handle{}, err
	}
	// The job may need what it installs: a failure is logged and retried at
	// the next job, as windows.package is.
	if err := h.ensureSetup(ctx); err != nil {
		h.log.Warn("mac guest setup failed before a job", "host", h.cfg.Name, "error", err.Error())
	}
	h.ensurePackages(ctx, spec.Tools)
	h.ensureRust(ctx, spec.Rust)                 // after setup and packages, which may install rustup
	esc := strings.ReplaceAll(runCmd, "$", `\$`) // the heredoc expands only $D
	prune := ""
	if h.idle() { // another job may be building from these caches
		prune = strings.Replace(pruneScript, "PRUNE_KB", strconv.Itoa(pruneBelowKB), 1)
	}
	cargoHome, cargoEnv := "", ""
	if h.cfg.Slots > 1 {
		cargoHome = cargoHomeScript
		cargoEnv = "<key>CARGO_HOME</key><string>$D/cargo</string>\n"
	}
	script := prune + h.pinScript(spec.KeepTools) + `set -e
B=` + h.base() + `
L=` + h.dir(spec.Name) + `
TOOLS=` + h.tools() + `
` + jobPathScript + `mkdir -p "$TOOLS"
` + takeSlotScript(h.cfg.Slots) + `cp -Rc ` + h.template() + ` "$D" 2>/dev/null || cp -R ` + h.template() + ` "$D"
ln -s "$D" "$L"
` + cargoHome + `umask 077
printf '%s' '` + spec.JITConfig + `' > "$D/.jit"
cat > "$D/job.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + h.label(spec.Name) + `</string>
<key>RunAtLoad</key><true/>
<key>EnvironmentVariables</key><dict>
<key>RUNNER_TOOL_CACHE</key><string>$TOOLS</string>
<key>AGENT_TOOLSDIRECTORY</key><string>$TOOLS</string>
<key>PATH</key><string>$JOBPATH</string>
` + cargoEnv + `</dict>
<key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string><string>` + esc + `</string><string>$D</string></array>
<key>StandardOutPath</key><string>$D/runner.log</string>
<key>StandardErrorPath</key><string>$D/runner.log</string>
</dict></plist>
PLIST
launchctl bootstrap ` + h.domain() + ` "$D/job.plist"`
	out, err := h.guest(ctx, script)
	if err != nil {
		_ = h.cleanup(context.WithoutCancel(ctx), spec.Name)
		return core.Handle{}, err
	}
	h.setActive(spec.Name, true)
	if strings.Contains(out, "pruned guest caches") {
		h.log.Info("mac guest was low on disk", "host", h.cfg.Name, "detail", strings.TrimSpace(out))
	}
	return core.Handle{RunnerName: spec.Name, BackendID: spec.Name, StartedAt: h.cfg.Now()}, nil
}

// Console implements core.ConsoleReader: the pages' tails, read in the guest.
func (h *Host) Console(ctx context.Context, hd core.Handle) ([]console.File, error) {
	if !h.valid(hd.RunnerName) {
		return nil, errBadRunner
	}
	out, err := h.guest(ctx, `D=`+h.dir(hd.RunnerName)+"\n"+console.ShScript(`"$D/_diag/pages"`))
	if err != nil {
		return nil, err
	}
	return console.Split([]byte(out)), nil
}

// guestUsage sets cpu (seconds) and mem (bytes) to the whole guest's: with one
// job at a time that also counts what it runs outside its process tree
// (simulators, build daemons).
const guestUsage = `cpu=$(ps -A -o time= | awk -F: '{s=0; for(i=1;i<=NF;i++) s=s*60+$i; t+=s} END {printf "%d", t}')
mem=$(ps -A -o rss= | awk '{t+=$1} END {printf "%d", t*1024}')
`

// jobUsage sets cpu and mem to one runner's: its launchd job ($pid), every
// process whose command or environment (-E) names its dir ($dir), and all their
// descendants. A daemon that left the tree still has the job's GITHUB_WORKSPACE.
// Whole-guest numbers would let a busy job hide a hung one next to it.
const jobUsage = `set -- $(ps -A -E -o pid=,ppid=,time=,rss=,command= | awk -v root="$pid" -v dir="$dir" '
{ n=split($3, p, ":"); s=0; for(i=1;i<=n;i++) s=s*60+p[i]
  up[$1]=$2; cpu[$1]=s; rss[$1]=$4; if ($1==root || index($0, dir)) mine[$1]=1 }
END { do { more=0; for (x in up) if (!(x in mine) && (up[x] in mine)) { mine[x]=1; more=1 } } while (more)
  for (x in mine) if (x in up) { c+=cpu[x]; m+=rss[x] }
  printf "%d %d", c, m*1024 }')
cpu=${1:-0} mem=${2:-0}
`

// usageScript sets cpu and mem for a runner's Stats. Runner names are checked
// by valid, so they are safe in the script.
func (h *Host) usageScript(runner string) string {
	if h.cfg.Slots <= 1 {
		return guestUsage
	}
	return `B=` + h.base() + `
` + slotOf + `pid=$(launchctl print ` + h.domain() + `/` + h.label(runner) + ` 2>/dev/null | awk '$1=="pid" && $2=="=" {print $3; exit}')
dir=$(slot_of "$D")
if [ "$dir" = "$D" ]; then dir='/runners/` + runner + `'; fi
dir="$dir/"
` + jobUsage
}

// Stats implements core.Backend: the runner's launchd state, and the CPU and
// memory usageScript counts.
func (h *Host) Stats(ctx context.Context, hd core.Handle) (core.Usage, error) {
	u := core.Usage{SampledAt: h.cfg.Now()}
	if !h.valid(hd.RunnerName) {
		return u, errBadRunner
	}
	out, err := h.guest(ctx, `D=`+h.dir(hd.RunnerName)+`
a=0; launchctl print `+h.domain()+`/`+h.label(hd.RunnerName)+` 2>/dev/null | grep -q "state = running" && a=1
`+h.usageScript(hd.RunnerName)+`log=$(du -sk "$D/_diag" 2>/dev/null | cut -f1)
echo "alive=$a cpu=$cpu mem=$mem log=${log:-0}"
`+h.markUsed(`ps -A -o command=`))
	if err != nil {
		return u, err
	}
	for _, kv := range strings.Fields(out) {
		k, v, _ := strings.Cut(kv, "=")
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "alive":
			u.Alive = n == 1
		case "cpu":
			u.CPUSeconds = float64(n)
		case "mem":
			u.MemCurrent = n
		case "log":
			u.LogBytes = n * 1024
		}
	}
	return u, nil
}

// Stop implements core.Backend; launchd sends SIGTERM, then SIGKILL.
func (h *Host) Stop(ctx context.Context, hd core.Handle, _ time.Duration) error {
	if !h.valid(hd.RunnerName) {
		return errBadRunner
	}
	_, err := h.guest(ctx, `launchctl bootout `+h.domain()+`/`+h.label(hd.RunnerName)+` 2>/dev/null; true`)
	return err
}

// Cleanup implements core.Backend: stop the job and remove its runner dir.
// It holds the host's slot meanwhile and, once the VM is idle, keeps the tool
// cache in budget. A dir that cannot be removed is retried by the periodic
// reconcile.
func (h *Host) Cleanup(ctx context.Context, runner string) error {
	if !h.valid(runner) {
		return errBadRunner
	}
	h.maint.Lock()
	defer h.maint.Unlock()
	was := h.setActive(runner, false)
	err := h.cleanup(ctx, runner)
	if was && h.idle() {
		h.busy.Store(true)
		h.idleCleanup(ctx, false, true)
		h.busy.Store(false)
	}
	return err
}

// cleanup records the tools the runner's logs name as used, stops its
// launchd job, kills what it left running and removes its dir, then its link: a
// dir that stays keeps its slot. The caller holds maint.
func (h *Host) cleanup(ctx context.Context, runner string) error {
	_, err := h.guest(ctx, `B=`+h.base()+`
D=`+h.dir(runner)+`
`+slotOf+wipe+h.markUsed(`grep -rhaF "$T/" "$D/_diag" "$D/_work/_temp"`)+`
launchctl bootout `+h.domain()+`/`+h.label(runner)+` 2>/dev/null
wipe "$(slot_of "$D")" && rm -rf "$D"`)
	return err
}

// List implements core.Backend: runner dirs in the guest.
func (h *Host) List(ctx context.Context) ([]core.Handle, error) {
	out, err := h.guest(ctx, `cd `+h.base()+`/runners 2>/dev/null || exit 0
for d in *; do [ -d "$d" ] && echo "$d $(stat -f %B "$d")"; done; true`)
	if err != nil {
		return nil, err
	}
	var hs []core.Handle
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		name, at, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !h.valid(name) {
			continue
		}
		t, _ := strconv.ParseInt(at, 10, 64)
		hs = append(hs, core.Handle{RunnerName: name, BackendID: name, StartedAt: time.Unix(t, 0)})
	}
	return hs, nil
}

// Adopt implements hostpool.Member; a launchd job needs no re-plumbing, but
// the runner counts as active so idle cleanup leaves the VM alone.
func (h *Host) Adopt(_ context.Context, hd core.Handle) error {
	if h.valid(hd.RunnerName) {
		h.setActive(hd.RunnerName, true)
	}
	return nil
}

var _ core.ConsoleReader = (*Host)(nil)
