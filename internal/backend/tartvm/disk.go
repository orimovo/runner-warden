package tartvm

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/repoconf"
)

// DiskPolicy is how a host keeps its guest's disk in check.
type DiskPolicy struct {
	// ToolCacheMax is the tool cache's budget in bytes (0: no budget). Past
	// it, the least recently used tool versions are removed between jobs
	// until the cache is at ToolCacheTarget.
	ToolCacheMax    int64
	ToolCacheTarget int64
	// Pinned are "tool" or "tool/version" patterns (path.Match) never removed.
	Pinned []string
	// MinGuestFree and MinHostFree are the free bytes the guest's data volume
	// and the Mac's tart storage need before a job is accepted (0: no check).
	MinGuestFree int64
	MinHostFree  int64
	// AbandonGrace is how old a runner dir with no job and no process must
	// be before reconcile removes it (default 10m).
	AbandonGrace time.Duration
}

const (
	defaultAbandonGrace = 10 * time.Minute
	// checkEvery spaces the periodic free-space check and reconcile out
	// (every probe while the host is paused, so it resumes promptly).
	checkEvery = 5 * time.Minute
	// scanEvery spaces tool-cache scans and the tart VM listing out: du over
	// several SDKs and tart list both take a while.
	scanEvery = 30 * time.Minute
	// forcePruneKB makes pruneScript clear the guest's caches whatever is free.
	forcePruneKB = 1 << 50
)

// usedDir records each tool version's last use as a file's mtime. It lives
// beside the tool cache, not in it: some SDKs (Flutter) are git checkouts
// that would see a stray file as a local change.
func (h *Host) usedDir() string { return base + h.cfg.Instance + `/tool-used"` }

// markUsed is a guest snippet that records a use of every tool version whose
// path appears in src's output (a command line; it may read $T, the tool
// cache). Processes running from the cache are sampled with each Stats, and
// the runner's logs are read at cleanup.
func (h *Host) markUsed(src string) string {
	return `T=` + h.tools() + `
U=` + h.usedDir() + `
{ { ` + src + `; } 2>/dev/null | tr ' :="'"'"'' '\n\n\n\n\n' | while IFS= read -r a; do
  case "$a" in "$T"/?*/?*) r=${a#"$T"/}; t=${r%%/*}; r=${r#*/}; echo "$t/${r%%/*}";; esac
done | sort -u | while IFS= read -r p; do
  [ -d "$T/$p" ] && mkdir -p "$U/${p%%/*}" && touch "$U/$p"
done; } >/dev/null 2>&1; true`
}

// pinsDir holds each repo's keep_tools, one file per repo; its mtime is the
// repo's last job here, so pins of a repo that stopped running jobs lapse.
func (h *Host) pinsDir() string { return base + h.cfg.Instance + `/tool-pins"` }

// pinLapse is how long a repo's pins last after its last job on the host.
const pinLapse = 30 * 24 * time.Hour

var safeRepo = regexp.MustCompile(`^[a-z0-9_.-]+/[a-z0-9_.-]+$`)

// pinScript records a repo's keep_tools in the guest ("" when they are
// unknown, keeping its earlier pins). Patterns are checked by repoconf; a
// pattern or repo name that is not shell-safe is dropped here as well.
func (h *Host) pinScript(p *core.ToolPins) string {
	if p == nil || !safeRepo.MatchString(p.Repo) || strings.Contains(p.Repo, "..") {
		return ""
	}
	var lines []string
	for _, pat := range p.Patterns {
		if repoconf.ValidToolPattern(pat) {
			lines = append(lines, pat)
		}
	}
	f := `"$P/` + strings.ReplaceAll(p.Repo, "/", "__") + `"`
	if len(lines) == 0 {
		return "P=" + h.pinsDir() + "\nrm -f " + f + "\n"
	}
	return "P=" + h.pinsDir() + "\nmkdir -p \"$P\" && cat > " + f + " <<'PINS'\n" + strings.Join(lines, "\n") + "\nPINS\n"
}

// parsePins reads scanToolsScript's pin lines: pattern -> repo, for repos
// whose last job here is within pinLapse.
func parsePins(out string) map[string]string {
	pins := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 4 || f[0] != "pin" || f[3] == "" {
			continue
		}
		age, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || time.Duration(age)*time.Second > pinLapse {
			continue
		}
		if _, ok := pins[f[3]]; !ok {
			pins[f[3]] = strings.ReplaceAll(f[1], "__", "/")
		}
	}
	return pins
}

func (h *Host) setActive(runner string, on bool) (was bool) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	was = h.active[runner]
	if on {
		h.active[runner] = true
	} else {
		delete(h.active, runner)
	}
	return was
}

func (h *Host) idle() bool {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return len(h.active) == 0
}

// Accepting reports whether the host takes new jobs: not while maintenance
// holds its slot, nor while it is paused for low disk. It never blocks.
func (h *Host) Accepting() bool {
	if h.busy.Load() {
		return false
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.disk.Paused == ""
}

// Disk is the host's disk as last checked; it never blocks.
func (h *Host) Disk() core.HostDisk {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	d := h.disk
	d.Tools = slices.Clone(d.Tools)
	d.Evicted = slices.Clone(d.Evicted)
	d.Unused = slices.Clone(d.Unused)
	return d
}

func (h *Host) update(f func(d *core.HostDisk)) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	f(&h.disk)
}

// periodic runs after a good probe with maint held: it retries abandoned
// runner dirs, re-checks free space (lifting or setting a pause) and, while
// the VM is idle, keeps the tool cache in budget.
func (h *Host) periodic(ctx context.Context) {
	h.stateMu.Lock()
	due := h.disk.Paused != "" || h.cfg.Now().Sub(h.checked) >= checkEvery
	h.stateMu.Unlock()
	if !due {
		return
	}
	h.busy.Store(true)
	defer h.busy.Store(false)
	h.stateMu.Lock()
	h.checked = h.cfg.Now()
	h.stateMu.Unlock()
	h.reconcile(ctx)
	if h.idle() {
		h.idleCleanup(ctx, false, false)
		if err := h.ensureSetup(ctx); err != nil {
			h.log.Warn("mac guest setup failed", "host", h.cfg.Name, "error", err.Error())
		}
	}
	if reason := h.lowSpace(h.measureFree(ctx)); reason != "" && h.idle() {
		h.idleCleanup(ctx, true, true)
		h.setPaused(h.lowSpace(h.measureFree(ctx)))
	} else {
		h.setPaused(reason)
	}
}

// admit is Start's free-space gate, with maint held: when either disk is
// below its minimum it cleans up an idle VM and checks again, and if space is
// still short it pauses the host and refuses.
func (h *Host) admit(ctx context.Context) error {
	if h.cfg.Disk.MinGuestFree <= 0 && h.cfg.Disk.MinHostFree <= 0 {
		return nil
	}
	f := h.measureFree(ctx)
	h.log.Info("mac host disk checked before a job", "host", h.cfg.Name,
		"guest_free", f.guestFree, "host_free", f.hostFree)
	reason := h.lowSpace(f)
	if reason != "" && h.idle() {
		h.log.Info("mac host low on disk before a job; cleaning up", "host", h.cfg.Name, "detail", reason)
		h.idleCleanup(ctx, true, true)
		reason = h.lowSpace(h.measureFree(ctx))
	}
	h.setPaused(reason)
	if reason != "" {
		return fmt.Errorf("mac host %s paused: %s", h.cfg.Name, reason)
	}
	return nil
}

func (h *Host) setPaused(reason string) {
	h.stateMu.Lock()
	was := h.disk.Paused
	h.disk.Paused = reason
	h.stateMu.Unlock()
	switch {
	case reason != "" && was == "":
		h.log.Warn("mac host paused: disk full", "host", h.cfg.Name, "detail", reason)
	case reason == "" && was != "":
		h.log.Info("mac host resumed: disk has room again", "host", h.cfg.Name)
	}
}

type freeSpace struct{ guestFree, guestSize, hostFree, hostSize int64 }

// measureFree reads the guest's data volume and the Mac's tart storage.
// Either is -1 when it could not be read: an unreadable disk never pauses.
func (h *Host) measureFree(ctx context.Context) freeSpace {
	f := freeSpace{-1, -1, -1, -1}
	const awk = ` | awk 'NR==2{print $2, $4}'`
	if out, err := h.guest(ctx, `df -k /System/Volumes/Data`+awk); err == nil {
		f.guestSize, f.guestFree = parseDF(out)
	} else {
		h.log.Debug("guest df failed", "host", h.cfg.Name, "error", err.Error())
	}
	out, errs, code, err := h.cfg.Cmd.Command(ctx, "/bin/sh -s", `D="${TART_HOME:-$HOME/.tart}"; [ -d "$D" ] || D="$HOME"
df -k "$D"`+awk+"\n")
	if err == nil && code == 0 {
		f.hostSize, f.hostFree = parseDF(out)
	} else {
		h.log.Debug("mac host df failed", "host", h.cfg.Name, "error", fmt.Sprint(err, " ", tail(errs)))
	}
	h.update(func(d *core.HostDisk) {
		d.CheckedAt = h.cfg.Now()
		d.GuestFree, d.GuestSize, d.HostFree, d.HostSize = f.guestFree, f.guestSize, f.hostFree, f.hostSize
	})
	return f
}

func parseDF(out string) (size, free int64) {
	fs := strings.Fields(out)
	if len(fs) < 2 {
		return -1, -1
	}
	s, err1 := strconv.ParseInt(fs[0], 10, 64)
	a, err2 := strconv.ParseInt(fs[1], 10, 64)
	if err1 != nil || err2 != nil {
		return -1, -1
	}
	return s * 1024, a * 1024
}

// lowSpace names each filesystem below its minimum, or "".
func (h *Host) lowSpace(f freeSpace) string {
	var low []string
	if m := h.cfg.Disk.MinGuestFree; m > 0 && f.guestFree >= 0 && f.guestFree < m {
		low = append(low, fmt.Sprintf("guest disk %s has %s free, needs %s", h.cfg.VM, gib(f.guestFree), gib(m)))
	}
	if m := h.cfg.Disk.MinHostFree; m > 0 && f.hostFree >= 0 && f.hostFree < m {
		low = append(low, fmt.Sprintf("Mac's tart disk has %s free, needs %s", gib(f.hostFree), gib(m)))
	}
	return strings.Join(low, "; ")
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }

// idleCleanup runs while no runner is active, with maint held. It trims the
// tool cache when it is over budget (force: when the disk is short, down to
// the target even under the budget, after clearing the guest's rebuildable
// caches) and refreshes the list of unused tart VMs. The tool cache is
// measured with rescan (after a job), else at most every scanEvery.
func (h *Host) idleCleanup(ctx context.Context, force, rescan bool) {
	if force {
		out, err := h.guest(ctx, strings.Replace(pruneScript, "PRUNE_KB", strconv.Itoa(forcePruneKB), 1))
		if err != nil {
			h.log.Warn("mac guest cache prune failed", "host", h.cfg.Name, "error", err.Error())
		} else if s := strings.TrimSpace(out); s != "" {
			h.log.Info("mac guest caches cleared", "host", h.cfg.Name, "detail", s)
		}
	}
	h.stateMu.Lock()
	scan := force || rescan || h.trimmed.IsZero() || h.cfg.Now().Sub(h.trimmed) >= scanEvery
	vms := h.vmsAt.IsZero() || h.cfg.Now().Sub(h.vmsAt) >= scanEvery
	h.stateMu.Unlock()
	if scan {
		h.pruneRust(ctx)
		h.trimTools(ctx, force)
		h.measureGuestCaches(ctx, nil)
	}
	if vms {
		h.listUnusedVMs(ctx)
	}
}

// trimTools measures the tool cache and removes the least recently used
// versions that are not pinned until it is at the target, once it is over
// the budget (or, with force, whenever it is above the target).
func (h *Host) trimTools(ctx context.Context, force bool) { _, _ = h.trimToolsDry(ctx, force, false) }

// trimToolsDry is trimTools that, with dry, only says what it would remove.
// It returns the versions removed (or that would be).
func (h *Host) trimToolsDry(ctx context.Context, force, dry bool) ([]core.ToolVersion, error) {
	tools, err := h.scanTools(ctx)
	if err != nil {
		h.log.Warn("mac tool cache scan failed", "host", h.cfg.Name, "error", err.Error())
		return nil, err
	}
	var total int64
	for _, t := range tools {
		total += t.Bytes
	}
	victims := pickEvictions(tools, total, h.cfg.Disk, force)
	if dry {
		h.stateMu.Lock()
		h.disk.ToolCache, h.disk.Tools = total, tools
		h.stateMu.Unlock()
		return victims, nil
	}
	var gone []core.ToolVersion
	if len(victims) > 0 {
		var sb strings.Builder
		sb.WriteString("T=" + h.tools() + "\nU=" + h.usedDir() + "\n")
		for _, v := range victims {
			core.CmdLog(ctx, "tart exec %s rm -rf _tool/%s  (%s, unused longest)", h.cfg.VM, v.Name, core.SizeText(v.Bytes))
			fmt.Fprintf(&sb, "rm -rf \"$T/%s\" \"$U/%s\" && echo \"gone %s\"\nrmdir \"$T/%s\" \"$U/%s\" 2>/dev/null\n",
				v.Name, v.Name, v.Name, path.Dir(v.Name), path.Dir(v.Name))
		}
		out, err := h.guest(ctx, sb.String()+"true")
		for _, v := range victims {
			if strings.Contains(out, "gone "+v.Name+"\n") {
				gone = append(gone, v)
				total -= v.Bytes
				h.log.Info("mac tool cache: removed least recently used tool", "host", h.cfg.Name, "tool", v.Name,
					"bytes", v.Bytes, "last_used", v.LastUsed)
			}
		}
		if err != nil {
			h.log.Warn("mac tool cache trim failed", "host", h.cfg.Name, "error", err.Error())
		}
		tools = slices.DeleteFunc(tools, func(t core.ToolVersion) bool {
			return slices.ContainsFunc(gone, func(g core.ToolVersion) bool { return g.Name == t.Name })
		})
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	h.trimmed = h.cfg.Now()
	h.disk.ToolCache, h.disk.Tools = total, tools
	if len(victims) > 0 {
		h.disk.Evicted = gone
	}
	if budget := h.cfg.Disk.ToolCacheMax; budget > 0 && total > budget && !h.reported["over"] {
		h.reported["over"] = true
		h.log.Warn("mac tool cache stays over budget: what is left is pinned or could not be removed",
			"host", h.cfg.Name, "bytes", total, "max", budget)
	} else if total <= h.cfg.Disk.ToolCacheMax {
		delete(h.reported, "over")
	}
	return gone, err
}

// safeTool is a tool/version name that is safe in a double-quoted shell word.
var safeTool = regexp.MustCompile(`^[A-Za-z0-9_+][A-Za-z0-9._+-]*/[A-Za-z0-9_+][A-Za-z0-9._+-]*$`)

// pickEvictions chooses the versions to remove, oldest use first. tools is
// most recently used first.
func pickEvictions(tools []core.ToolVersion, total int64, p DiskPolicy, force bool) []core.ToolVersion {
	if p.ToolCacheMax <= 0 || (total <= p.ToolCacheMax && (!force || total <= p.ToolCacheTarget)) {
		return nil
	}
	var out []core.ToolVersion
	for i := len(tools) - 1; i >= 0 && total > p.ToolCacheTarget; i-- {
		t := tools[i]
		if t.Pinned || !safeTool.MatchString(t.Name) {
			continue
		}
		out = append(out, t)
		total -= t.Bytes
	}
	return out
}

// pinned reports whether a tool/version matches a pinned pattern.
func pinned(name string, patterns []string) bool {
	tool, _, _ := strings.Cut(name, "/")
	for _, p := range patterns {
		target := name
		if !strings.Contains(p, "/") {
			target = tool
		}
		if ok, _ := path.Match(p, target); ok {
			return true
		}
	}
	return false
}

// scanToolsScript lists every tool version: name, KiB, created, last use.
const scanToolsScript = `cd "$T" 2>/dev/null || exit 0
for v in */*; do [ -d "$v" ] || continue
  kb=$(du -sk "$v" 2>/dev/null | cut -f1)
  b=$(stat -f %B "$v" 2>/dev/null || echo 0)
  u=$(stat -f %m "$U/$v" 2>/dev/null || echo 0)
  printf 'tool\t%s\t%s\t%s\t%s\n' "$v" "${kb:-0}" "$b" "$u"
done
now=$(date +%s)
for f in "$P"/*; do [ -f "$f" ] || continue
  a=$((now - $(stat -f %m "$f")))
  while IFS= read -r l; do printf 'pin\t%s\t%s\t%s\n' "${f##*/}" "$a" "$l"; done < "$f"
done; true`

func (h *Host) scanTools(ctx context.Context) ([]core.ToolVersion, error) {
	out, err := h.guest(ctx, "T="+h.tools()+"\nU="+h.usedDir()+"\nP="+h.pinsDir()+"\n"+scanToolsScript)
	if err != nil {
		return nil, err
	}
	return parseTools(out, h.cfg.Disk.Pinned, parsePins(out)), nil
}

// parseTools reads scanToolsScript's output, most recently used first. A
// version never seen in use counts as used when it was installed.
func parseTools(out string, pins []string, repoPins map[string]string) []core.ToolVersion {
	var tools []core.ToolVersion
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 5 || f[0] != "tool" {
			continue
		}
		kb, _ := strconv.ParseInt(f[2], 10, 64)
		born, _ := strconv.ParseInt(f[3], 10, 64)
		used, _ := strconv.ParseInt(f[4], 10, 64)
		t := core.ToolVersion{Name: f[1], Bytes: kb * 1024, LastUsed: time.Unix(max(born, used), 0), Pinned: pinned(f[1], pins)}
		if !t.Pinned {
			for _, pat := range slices.Sorted(maps.Keys(repoPins)) {
				if pinned(f[1], []string{pat}) {
					t.Pinned, t.PinnedBy = true, repoPins[pat]
					break
				}
			}
		}
		tools = append(tools, t)
	}
	slices.SortStableFunc(tools, func(a, b core.ToolVersion) int { return b.LastUsed.Compare(a.LastUsed) })
	return tools
}

// reconcile retries cleanup of runner dirs that no active runner owns, whose
// launchd job and processes are gone, and that are older than the grace
// period: left by a failed cleanup or a restart. maint is held.
func (h *Host) reconcile(ctx context.Context) { h.reconcileDirs(ctx, false) }

// reconcileDirs removes the abandoned runner dirs (with dry, only lists them)
// and returns their names.
func (h *Host) reconcileDirs(ctx context.Context, dry bool) []string {
	out, err := h.guest(ctx, `B=`+h.base()+`
`+slotOf+`cd "$B/runners" 2>/dev/null || exit 0
now=$(date +%s); P=$(ps -A -o command= 2>/dev/null)
for d in *; do [ -d "$d" ] || continue
  r=0; launchctl print `+h.domain()+`/rw.`+h.cfg.Instance+`."$d" 2>/dev/null | grep -q "state = running" && r=1
  s=$(slot_of "$B/runners/$d")
  case "$P" in *"/runners/$d/"*|*"/runners/$d"|*"$s/"*) r=1;; esac
  printf 'dir\t%s\t%s\t%s\n' "$d" $((now - $(stat -f %m "$d"))) "$r"
done; true`)
	if err != nil {
		h.log.Debug("mac runner reconcile failed", "host", h.cfg.Name, "error", err.Error())
		return nil
	}
	grace := h.cfg.Disk.AbandonGrace
	if grace <= 0 {
		grace = defaultAbandonGrace
	}
	var done []string
	for _, name := range abandoned(out, grace, h.valid, func(n string) bool {
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		return h.active[n]
	}) {
		if dry {
			done = append(done, name)
			continue
		}
		if err := h.cleanup(ctx, name); err != nil {
			h.log.Warn("removing abandoned mac runner dir failed; retrying later", "host", h.cfg.Name, "runner", name, "error", err.Error())
			continue
		}
		h.log.Info("removed abandoned mac runner dir", "host", h.cfg.Name, "runner", name)
		h.update(func(d *core.HostDisk) { d.Abandoned++ })
		done = append(done, name)
	}
	return done
}

// abandoned picks the dirs in reconcile's output that are safe to remove.
func abandoned(out string, grace time.Duration, valid, active func(string) bool) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 4 || f[0] != "dir" {
			continue
		}
		age, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || f[3] != "0" || !valid(f[1]) || active(f[1]) || time.Duration(age)*time.Second < grace {
			continue
		}
		names = append(names, f[1])
	}
	return names
}

// tartEntry is one line of `tart list --format json`; sizes are in GB.
type tartEntry struct {
	Source  string   `json:"Source"`
	Name    string   `json:"Name"`
	Size    *float64 `json:"Size"`
	Running bool     `json:"Running"`
	State   string   `json:"State"`
}

// listUnusedVMs reports the Mac's tart VMs other than this host's that are
// stopped, and its cached images. Nothing is deleted: only a person can tell
// whether a VM is still needed as a template.
func (h *Host) listUnusedVMs(ctx context.Context) {
	out, errs, code, err := h.cfg.Cmd.Command(ctx, h.cfg.Tart+" list --format json", "")
	if err != nil || code != 0 {
		h.log.Debug("tart list failed", "host", h.cfg.Name, "error", fmt.Sprint(err, " ", tail(errs)))
		return
	}
	ours := append([]string{h.cfg.VM}, h.cfg.SiblingVMs...)
	unused, err := unusedVMs(out, ours)
	if err != nil {
		h.log.Debug("tart list unreadable", "host", h.cfg.Name, "error", err.Error())
		return
	}
	used, _ := usedVMs(out, ours)
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	h.vmsAt = h.cfg.Now()
	h.disk.Unused, h.disk.VMs = unused, used
	for _, v := range unused {
		if !h.reported["vm:"+v.Name] {
			h.reported["vm:"+v.Name] = true
			h.log.Info("mac host has a tart VM or image runner-warden does not use; delete it from the cloud's Storage page or with runner-warden cleanup if it is no longer needed",
				"host", h.cfg.Name, "vm", v.Name, "source", v.Source, "bytes", v.Bytes)
		}
	}
}

// usedVMs are the VMs in tart list that runner-warden runs (ours).
func usedVMs(out string, ours []string) ([]core.TartVM, error) {
	var es []tartEntry
	if err := json.Unmarshal([]byte(out), &es); err != nil {
		return nil, err
	}
	var vs []core.TartVM
	for _, e := range es {
		if !slices.Contains(ours, e.Name) {
			continue
		}
		v := core.TartVM{Name: e.Name, Source: e.Source, State: e.State}
		if e.Size != nil {
			v.Bytes = int64(*e.Size * 1e9)
		}
		vs = append(vs, v)
	}
	return vs, nil
}

// guestCacheScript sizes, in KiB, the folders pruneScript empties and the
// abandoned runner dirs named after it ($R holds the runners dir).
const guestCacheScript = `H=$(eval echo ~)
for p in GUEST_CACHE_PATHS; do
  kb=$(du -sk "$H/$p" 2>/dev/null | cut -f1)
  printf 'cache\t%s\t%s\n' "$p" "${kb:-0}"
done
for d in ABANDONED; do
  [ -d "$R/$d" ] || continue
  kb=$(du -sk "$R/$d/" 2>/dev/null | cut -f1)
  printf 'abandoned\t%s\t%s\n' "$d" "${kb:-0}"
done; true`

// measureGuestCaches sizes the guest's rebuildable caches and the named
// abandoned runner dirs with du, read-only, so it may run during a job.
func (h *Host) measureGuestCaches(ctx context.Context, abandoned []string) {
	var names []string
	for _, a := range abandoned {
		if h.valid(a) {
			names = append(names, a)
		}
	}
	script := strings.NewReplacer("GUEST_CACHE_PATHS", `"`+strings.Join(guestCachePaths, `" "`)+`"`,
		"ABANDONED", strings.Join(names, " ")).Replace(guestCacheScript)
	out, err := h.guest(ctx, "R="+h.base()+"/runners\n"+script)
	if err != nil {
		h.log.Debug("mac guest cache sizing failed", "host", h.cfg.Name, "error", err.Error())
		return
	}
	caches, dirs := parseGuestCaches(out)
	h.update(func(d *core.HostDisk) { d.GuestCaches, d.AbandonedBytes = caches, dirs })
}

// parseGuestCaches reads guestCacheScript's output: the caches' bytes and
// the abandoned runner dirs' bytes.
func parseGuestCaches(out string) (caches, abandoned int64) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 3 {
			continue
		}
		kb, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || kb < 0 {
			continue
		}
		switch f[0] {
		case "cache":
			caches += kb * 1024
		case "abandoned":
			abandoned += kb * 1024
		}
	}
	return caches, abandoned
}

func unusedVMs(out string, ours []string) ([]core.TartVM, error) {
	var es []tartEntry
	if err := json.Unmarshal([]byte(out), &es); err != nil {
		return nil, err
	}
	// tart lists a pulled image under its tag and again under its digest; the
	// tag is a link to the digest's files, so a pair of the same repository
	// and size is one image.
	tagged := map[string]bool{}
	for _, e := range es {
		if repo, ok := ociRepo(e.Name); ok && !strings.Contains(e.Name, "@") {
			tagged[repo+"|"+sizeKey(e.Size)] = true
		}
	}
	var vs []core.TartVM
	for _, e := range es {
		if slices.Contains(ours, e.Name) || e.Running {
			continue
		}
		if repo, ok := ociRepo(e.Name); ok && strings.Contains(e.Name, "@") && tagged[repo+"|"+sizeKey(e.Size)] {
			continue
		}
		v := core.TartVM{Name: e.Name, Source: e.Source, State: e.State}
		if e.Size != nil {
			v.Bytes = int64(*e.Size * 1e9)
		}
		if strings.EqualFold(e.Source, "oci") {
			v.Comment = "cached image: tart pulls it again if a clone needs it"
		} else {
			v.Comment = "stopped and not configured here: keep it if it is a template"
		}
		vs = append(vs, v)
	}
	slices.SortFunc(vs, func(a, b core.TartVM) int { return cmp.Compare(b.Bytes, a.Bytes) })
	return vs, nil
}

// ociRepo is an image name's repository: "ghcr.io/a/b" for "ghcr.io/a/b:tag"
// or "ghcr.io/a/b@sha256:…"; ok is false for a local VM's name.
func ociRepo(name string) (string, bool) {
	if i := strings.Index(name, "@"); i > 0 {
		return name[:i], true
	}
	slash := strings.LastIndex(name, "/")
	if i := strings.LastIndex(name, ":"); i > slash && slash > 0 {
		return name[:i], true
	}
	return "", false
}

func sizeKey(f *float64) string {
	if f == nil {
		return "-"
	}
	return strconv.FormatFloat(*f, 'f', -1, 64)
}

// CleanupNow runs the idle cleanup on request, as a low-disk check would:
// it holds the slot, clears the guest's rebuildable caches, removes abandoned
// runner dirs, trims the tool cache to its target, refreshes the unused VMs
// and checks free space before and after. With dry it changes nothing and
// reports what it would remove. A running job makes it wait until wait has
// passed, then give up.
func (h *Host) CleanupNow(ctx context.Context, dry bool, wait time.Duration) core.HostCleanup {
	r := core.HostCleanup{Host: h.cfg.Name, DryRun: dry}
	if !h.Up() {
		r.Error = "host is unreachable"
		return r
	}
	deadline := h.cfg.Now().Add(wait)
	for {
		h.maint.Lock()
		if h.idle() {
			break
		}
		h.maint.Unlock()
		if !h.cfg.Now().Before(deadline) {
			r.Error = "a job is running on it; try again when it finishes, or pass --wait"
			return r
		}
		select {
		case <-ctx.Done():
			r.Error = "gave up waiting for the running job: " + ctx.Err().Error()
			return r
		case <-time.After(5 * time.Second):
		}
	}
	defer h.maint.Unlock()
	h.busy.Store(true)
	defer h.busy.Store(false)
	h.measureFree(ctx)
	r.Before = h.Disk()
	r.Abandoned = h.reconcileDirs(ctx, dry)
	if dry {
		h.measureGuestCaches(ctx, r.Abandoned)
	}
	if !dry {
		for _, d := range r.Abandoned {
			core.CmdLog(ctx, "tart exec %s rm -rf runners/%s  (abandoned runner dir)", h.cfg.VM, d)
		}
		for _, p := range guestCachePaths {
			core.CmdLog(ctx, "tart exec %s rm -rf ~/%s/*", h.cfg.VM, p)
		}
		core.CmdLog(ctx, "tart exec %s xcrun simctl delete unavailable", h.cfg.VM)
		out, err := h.guest(ctx, strings.Replace(pruneScript, "PRUNE_KB", strconv.Itoa(forcePruneKB), 1))
		if s := strings.TrimSpace(out); s != "" {
			core.CmdLog(ctx, "  %s", s)
		}
		if err != nil {
			core.CmdLog(ctx, "  failed: %s", err.Error())
		}
		if err != nil {
			r.Error = "clearing guest caches: " + err.Error()
		} else {
			r.CachesCleared = true
			if s := strings.TrimSpace(out); s != "" {
				h.log.Info("mac guest caches cleared on request", "host", h.cfg.Name, "detail", s)
			}
		}
	}
	if !dry {
		h.pruneRust(ctx)
		h.measureGuestCaches(ctx, nil)
	}
	tools, err := h.trimToolsDry(ctx, true, dry)
	if err != nil && r.Error == "" {
		r.Error = "tool cache: " + err.Error()
	}
	r.Tools = tools
	h.listUnusedVMs(ctx)
	f := h.measureFree(ctx)
	if !dry {
		h.setPaused(h.lowSpace(f))
	}
	r.After = h.Disk()
	return r
}
