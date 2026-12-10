package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	dockerclient "github.com/docker/docker/client"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/orimovo/runner-warden/internal/backend/winvm"
	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
	"github.com/orimovo/runner-warden/internal/hookapi"
	"github.com/orimovo/runner-warden/internal/hostsetup"
	"github.com/orimovo/runner-warden/internal/naming"
	"github.com/orimovo/runner-warden/internal/registryauth"
)

// doc is one doctor run: what it has learnt so far and what it found.
type doc struct {
	ctx  context.Context
	o    doctorOpts
	root bool
	me   string
	exe  string

	inst     string
	cfg      *config.Config // nil: missing, unreadable or invalid
	cfgBytes []byte
	rep      *daemon.StatusReport // nil: the service did not answer
	active   bool                 // the systemd unit is active

	mu       sync.Mutex
	findings []finding
	needRoot []string
}

func (d *doc) add(sec, name string, l level, detail string, fix *doctorFix, more ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.findings = append(d.findings, finding{Section: sec, Name: name, Level: l, Detail: detail, Fix: fix, More: more})
}

// skip notes a check this account can't run; as root there is nobody
// better to ask, so nothing is noted.
func (d *doc) skip(what string) {
	if d.root {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Contains(d.needRoot, what) {
		d.needRoot = append(d.needRoot, what)
	}
}

// runDoctor runs every check. It never changes anything.
func runDoctor(ctx context.Context, o doctorOpts) *doctorReport {
	start := time.Now()
	d := &doc{ctx: ctx, o: o, root: os.Geteuid() == 0, me: currentUser()}
	d.exe, _ = os.Executable()
	if d.exe == "" {
		d.exe = "runner-warden"
	}
	inst, err := resolveInstance()
	if err != nil {
		d.add("Service", "Instance", lvFail, err.Error(),
			&doctorFix{Text: "Set up runner-warden on this host", Command: "sudo runner-warden setup"})
	} else {
		d.inst = inst
		d.loadConfig()
		d.service()
		d.access()
		d.budgets()
		d.configSync()
		d.cloud()
		d.github()
		d.linkedHosts()
	}
	d.thisHost()
	d.release()
	sort.SliceStable(d.findings, func(i, j int) bool {
		return slices.Index(sections, d.findings[i].Section) < slices.Index(sections, d.findings[j].Section)
	})
	return &doctorReport{Instance: d.inst, User: d.me, Root: d.root, Findings: d.findings, NeedRoot: d.needRoot, Took: time.Since(start)}
}

func (d *doc) unit() string { return "runner-warden@" + d.inst }

func (d *doc) restartFix() *doctorFix {
	return &doctorFix{Text: "Start the service again", Command: "sudo systemctl restart " + d.unit(), Root: true, Stops: d.active,
		argv: []string{"systemctl", "restart", d.unit()}}
}

func (d *doc) self(args ...string) []string { return append([]string{d.exe}, args...) }

// ---- service ----

func (d *doc) service() {
	const sec = "Service"
	if _, err := exec.LookPath("systemctl"); err != nil {
		d.add(sec, "Service", lvInfo, "no systemd on this machine: the runner-warden service runs on a Linux host", nil)
		return
	}
	unit := d.unit()
	props := systemdProps(d.ctx, unit, "LoadState", "ActiveState", "SubState", "Result", "ExecMainStatus", "NRestarts", "UnitFileState", "ActiveEnterTimestamp")
	switch {
	case props["LoadState"] == "not-found" || props["LoadState"] == "":
		d.add(sec, "Service", lvFail, unit+" is not installed",
			&doctorFix{Text: "Install the service", Command: "sudo runner-warden setup"})
	case props["ActiveState"] == "active":
		d.active = true
		since := ""
		if t := props["ActiveEnterTimestamp"]; t != "" {
			since = " since " + t
		}
		d.add(sec, "Service", lvOK, unit+" is running"+since, nil)
	case props["ActiveState"] == "activating" && props["SubState"] == "auto-restart":
		d.add(sec, "Service", lvFail, fmt.Sprintf("%s keeps crashing (%s restarts so far, last exit status %s)", unit, orQ(props["NRestarts"]), orQ(props["ExecMainStatus"])),
			d.restartFix(), d.journal(unit)...)
	default:
		state := props["ActiveState"]
		if r := props["Result"]; r != "" && r != "success" {
			state += ", " + r
			if s := props["ExecMainStatus"]; s != "" && s != "0" {
				state += " with exit status " + s
			}
		}
		d.add(sec, "Service", lvFail, unit+" is not running ("+state+")", d.restartFix(), d.journal(unit)...)
	}
	if props["LoadState"] == "loaded" && props["UnitFileState"] != "enabled" {
		d.add(sec, "Start at boot", lvWarn, unit+" is "+orQ(props["UnitFileState"])+", so it won't start after a reboot",
			&doctorFix{Text: "Start the service at boot", Command: "sudo systemctl enable " + unit, Root: true, argv: []string{"systemctl", "enable", unit}})
	}

	sock := config.SocketPath(d.inst)
	if _, err := os.Stat(sock); err != nil {
		why := "the service makes it when it starts"
		if d.active {
			why = "the service is running without it: restart it to make it again"
		}
		var fix *doctorFix
		if props["LoadState"] == "loaded" {
			fix = d.restartFix()
		}
		d.add(sec, "Control socket", lvFail, sock+" is missing: "+why, fix)
	} else {
		d.add(sec, "Control socket", lvOK, sock, nil)
		d.daemonStatus(sock)
	}
	if d.active {
		slice := naming.Slice(d.inst)
		if out, _ := exec.CommandContext(d.ctx, "systemctl", "is-active", slice).Output(); strings.TrimSpace(string(out)) != "active" {
			d.add(sec, "Job slice", lvWarn, slice+" is not active: job memory limits are not applied", d.restartFix())
		}
	}
}

func (d *doc) daemonStatus(sock string) {
	const sec = "Service"
	cl := hookapi.NewClient(sock)
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	defer cancel()
	var rep daemon.StatusReport
	if err := cl.Status(ctx, &rep); err != nil {
		if errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "permission denied") {
			d.add(sec, "Daemon", lvInfo, "can't ask it as "+d.me+": see Access", nil)
			return
		}
		d.add(sec, "Daemon", lvFail, "not answering on its socket: "+err.Error(), d.restartFix())
		return
	}
	d.rep = &rep
	running := 0
	for _, r := range rep.Runners {
		if r.RunID != 0 {
			running++
		}
	}
	s := fmt.Sprintf("answering: %s, %s running", orQ(rep.Version), plural(running, "job"))
	if rep.Starting != "" {
		d.add(sec, "Daemon", lvInfo, "starting: "+rep.Starting+" (it takes jobs once that is done)", nil)
	} else if rep.Scheduler.Draining {
		d.add(sec, "Daemon", lvWarn, s+", draining (taking no new jobs)",
			&doctorFix{Text: "Take jobs again", Command: "runner-warden drain --off", argv: d.self("drain", "--off")})
	} else {
		d.add(sec, "Daemon", lvOK, s, nil)
	}
	if rep.Version != "" && version != "dev" && strings.TrimPrefix(rep.Version, "v") != strings.TrimPrefix(version, "v") {
		d.add(sec, "Versions", lvWarn, "the service runs "+rep.Version+", this CLI is "+version,
			&doctorFix{Text: "Update to the latest release", Command: "runner-warden update", argv: d.self("update")})
	}
}

// systemdProps reads unit properties with systemctl show (no root needed).
func systemdProps(ctx context.Context, unit string, names ...string) map[string]string {
	args := []string{"show", unit}
	for _, n := range names {
		args = append(args, "-p", n)
	}
	out, _ := exec.CommandContext(ctx, "systemctl", args...).Output() //nolint:gosec // fixed property names, a runner-warden unit
	return parseProps(string(out))
}

func parseProps(s string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

// journal is the unit's last log lines, when this account may read them.
func (d *doc) journal(unit string) []string {
	out, err := exec.CommandContext(d.ctx, "journalctl", "-u", unit, "-n", "6", "-o", "cat", "--no-pager").Output() //nolint:gosec // a runner-warden unit
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "Hint:") || strings.Contains(l, "No journal files") || strings.Contains(l, "insufficient permissions") {
			continue
		}
		lines = append(lines, clikit.Cut(l, 140))
	}
	if len(lines) == 0 {
		if !d.root {
			d.skip("the service log")
		}
		return nil
	}
	return append([]string{"last log lines (runner-warden logs for more):"}, lines...)
}

// ---- access ----

func (d *doc) access() {
	const sec = "Access"
	if d.root {
		return
	}
	group := config.DefaultControlGroup
	if d.cfg != nil && d.cfg.ControlGroup != "" {
		group = d.cfg.ControlGroup
	}
	grant := &doctorFix{Text: "Create the " + group + " group, add " + d.me + " to it and share the socket with it",
		Command: "sudo runner-warden grant-access --user " + d.me, Root: true, argv: d.self("grant-access", "--user", d.me)}
	if group == "root" {
		d.add(sec, "Control group", lvInfo, `control_group is "root": only root can use the service (set control_group = "runner-warden" to use it without sudo)`, nil)
		return
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		d.add(sec, "Control group", lvFail, "the "+group+" group does not exist, so only root can use the service", grant)
		return
	}
	u, err := user.Current()
	if err != nil {
		return
	}
	ids, _ := u.GroupIds()
	if !slices.Contains(ids, g.Gid) {
		d.add(sec, "Control group", lvFail, d.me+" is not in the "+group+" group", grant)
	} else {
		note := ""
		if gids, _ := os.Getgroups(); !slices.Contains(gids, atoi(g.Gid)) {
			note = " (this login started before that; commands re-run themselves under the group)"
		}
		d.add(sec, "Control group", lvOK, d.me+" is in "+group+note, nil)
	}
	sock := config.SocketPath(d.inst)
	fi, err := os.Stat(sock)
	if err != nil {
		return // reported under Service
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && (strconv.FormatUint(uint64(st.Gid), 10) != g.Gid || fi.Mode().Perm()&0o060 != 0o060) {
		owner := strconv.FormatUint(uint64(st.Gid), 10)
		if og, err := user.LookupGroupId(owner); err == nil {
			owner = og.Name
		}
		d.add(sec, "Socket access", lvFail, fmt.Sprintf("%s belongs to group %s with mode %04o, not to %s", sock, owner, fi.Mode().Perm(), group), grant)
		return
	}
	if unix.Access(sock, unix.R_OK|unix.W_OK) != nil {
		d.add(sec, "Socket access", lvWarn, d.me+" can't open "+sock+" from this login yet; commands re-run themselves under "+group, nil)
		return
	}
	d.add(sec, "Socket access", lvOK, d.me+" can use the service without sudo", nil)
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// ---- config ----

func (d *doc) loadConfig() {
	const sec = "Config"
	path := config.Path(d.inst)
	data, err := os.ReadFile(path) //nolint:gosec // the instance's own config
	switch {
	case errors.Is(err, fs.ErrPermission):
		d.skip("the config")
		d.add(sec, "config.toml", lvInfo, "can't read "+path+" as "+d.me, nil)
		return
	case errors.Is(err, fs.ErrNotExist):
		d.add(sec, "config.toml", lvFail, path+" is missing", &doctorFix{Text: "Set up runner-warden", Command: "sudo runner-warden setup"})
		return
	case err != nil:
		d.add(sec, "config.toml", lvFail, err.Error(), nil)
		return
	}
	d.cfgBytes = data
	cfg, err := config.Load(path)
	if err != nil {
		fix := &doctorFix{Text: "Fix the config", Command: "sudoedit " + path + " && runner-warden config validate"}
		if src, _ := configsync.LoadSource(d.inst); src != nil {
			fix = &doctorFix{Text: "Fix the config in GitHub", Command: "edit " + src.Repo + "/" + src.Path + ", then runner-warden config sync"}
		}
		d.add(sec, "config.toml", lvFail, "invalid: "+err.Error(), fix)
		return
	}
	d.cfg = cfg
	hosts := len(cfg.Linux.Hosts) + len(cfg.MacOS.Hosts) + len(cfg.Windows.Hosts)
	d.add(sec, "config.toml", lvOK, fmt.Sprintf("valid: %s, %s linked", plural(len(cfg.Targets), "target"), plural(hosts, "host")), nil)
}

// budgets compares memory and disk budgets with what this host has.
func (d *doc) budgets() {
	const sec = "This host"
	if d.cfg == nil {
		return
	}
	if b := int64(d.cfg.Limits.MemoryBudget); b > 0 {
		if total := memTotal(); total > 0 {
			l, detail := judgeMemoryBudget(b, total)
			d.add(sec, "memory_budget", l, detail, nil)
		}
	}
	if d.cfg.AutoCache.On() && d.cfg.AutoCache.MaxSize > 0 {
		used := int64(0)
		if d.rep != nil {
			for _, u := range d.rep.AutoCaches {
				if u.Machine == "" {
					used += u.Bytes
				}
			}
		}
		if free, size, err := diskFree(existingDir(d.cfg.CacheDir)); err == nil {
			grow := int64(d.cfg.AutoCache.MaxSize) - used
			switch {
			case grow > free:
				d.add(sec, "Cache budget", lvWarn, fmt.Sprintf("auto_cache max_size %s, but only %s free on %s: lower max_size or free space",
					clikit.Size(int64(d.cfg.AutoCache.MaxSize)), clikit.Size(free), d.cfg.CacheDir),
					&doctorFix{Text: "Free disk space", Command: "runner-warden cleanup", argv: d.self("cleanup")})
			default:
				d.add(sec, "Cache budget", lvOK, fmt.Sprintf("auto_cache max_size %s fits (%s free of %s)", clikit.Size(int64(d.cfg.AutoCache.MaxSize)), clikit.Size(free), clikit.Size(size)), nil)
			}
		}
	}
}

// judgeMemoryBudget says whether a memory budget fits a machine's RAM.
func judgeMemoryBudget(budget, total int64) (level, string) {
	left := total - budget
	switch {
	case budget > total:
		return lvFail, fmt.Sprintf("%s is more than the %s of RAM here: jobs will be OOM-killed; lower memory_budget", clikit.Size(budget), clikit.Size(total))
	case left < 1<<30:
		return lvWarn, fmt.Sprintf("%s of %s RAM leaves %s for the system; keep at least 1.0 GiB", clikit.Size(budget), clikit.Size(total), clikit.Size(left))
	}
	return lvOK, fmt.Sprintf("%s of %s RAM (%s left for the system)", clikit.Size(budget), clikit.Size(total), clikit.Size(left))
}

func memTotal() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "MemTotal:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			return kb * 1024
		}
	}
	return 0
}

func diskFree(dir string) (free, size int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil //nolint:unconvert,gosec // block counts fit int64; field types differ by OS
}

func existingDir(dir string) string {
	for dir != "/" && dir != "" {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
		dir = parentDir(dir)
	}
	return "/"
}

// ---- cloud ----

// cloud reports the link to runner-warden Cloud, from the running service
// when it answered (it knows whether it is connected) or the link file.
func (d *doc) cloud() {
	const sec = "Cloud"
	var in cloudlink.Info
	switch {
	case d.rep != nil && d.rep.CloudLink != nil:
		in = *d.rep.CloudLink
	default:
		l, err := cloudlink.Load(d.inst)
		if errors.Is(err, fs.ErrPermission) {
			d.skip("cloud link")
			return
		}
		if err != nil {
			d.add(sec, "Link", lvWarn, "can't read the link: "+err.Error(), d.cloudFix("Link again", "link"))
			return
		}
		in = l.Info()
	}
	switch {
	case !in.Linked:
		d.add(sec, "Link", lvInfo, "not linked (Cloud in the menu, or runner-warden cloud link)", nil)
	case in.Revoked != "":
		d.add(sec, "Link", lvFail, cloudLine(in), d.cloudFix("Link again (the dashboard keeps this host's history)", "link"))
	case d.rep == nil:
		d.add(sec, "Link", lvInfo, "linked to "+cmp.Or(in.WorkspaceName, in.Workspace)+" as "+in.HostName+"; the service isn't answering, so whether it is connected is unknown", nil)
	case in.Connected:
		d.add(sec, "Link", lvOK, cloudLine(in), nil)
	default:
		d.add(sec, "Link", lvWarn, cloudLine(in), d.cloudFix("Look at the link, link again or unlink", ""))
	}
}

func (d *doc) cloudFix(text, sub string) *doctorFix {
	args := []string{"cloud"}
	if sub != "" {
		args = append(args, sub)
	}
	return &doctorFix{Text: text, Command: "runner-warden " + strings.Join(args, " "), argv: d.self(args...)}
}

// ---- config sync ----

func (d *doc) configSync() {
	const sec = "Config from GitHub"
	var st configsync.Status
	switch {
	case d.rep != nil && d.rep.ConfigSync != nil:
		st = *d.rep.ConfigSync
	default:
		s, err := configsync.LoadStatus(d.inst)
		if errors.Is(err, fs.ErrPermission) {
			d.skip("config sync")
			return
		}
		st = s
		if src, _ := configsync.LoadSource(d.inst); src != nil && !st.Linked() {
			st.Repo, st.Path, st.Ref, st.Interval = src.Repo, src.Path, src.Ref, src.Every().String()
		}
	}
	if !st.Linked() {
		d.add(sec, "Link", lvInfo, "not linked: config.toml is managed on this host (Link GitHub in the menu to change that)", nil)
		return
	}
	src := st.Repo + "/" + st.Path + "@" + st.Ref
	retry := &doctorFix{Text: "Try the refused commit again", Command: "runner-warden config sync --retry", argv: d.self("config", "sync", "--retry")}
	relink := &doctorFix{Text: "Link GitHub again", Command: "runner-warden config source", argv: d.self("config", "source")}
	switch st.Result {
	case configsync.ResultRejected:
		d.add(sec, "Link", lvFail, fmt.Sprintf("%s: commit %s was refused: %s (still running %s)", src, configsync.Short(st.Rejected), st.Error, orNone(configsync.Short(st.Commit))), retry)
	case configsync.ResultRolledBack:
		d.add(sec, "Link", lvFail, fmt.Sprintf("%s: the service could not start with %s and went back to the last good config: %s", src, configsync.Short(st.Rejected), st.Error), retry)
	case configsync.ResultError:
		d.add(sec, "Link", lvWarn, fmt.Sprintf("%s: the last check failed: %s", src, st.Error), relink)
	default:
		d.add(sec, "Link", lvOK, st.Summary(), nil)
	}
	if !st.CheckedAt.IsZero() {
		every, _ := time.ParseDuration(st.Interval)
		if every <= 0 {
			every = 5 * time.Minute
		}
		if age := time.Since(st.CheckedAt); age > max(3*every, 20*time.Minute) {
			why := ""
			if !d.active {
				why = ": the service is not running"
			}
			d.add(sec, "Last check", lvWarn, fmt.Sprintf("%s ago, it should check every %s%s", age.Round(time.Minute), every, why), nil)
		}
	}
	d.configDrift(st)
}

// configDrift compares the live config.toml with the file in GitHub.
func (d *doc) configDrift(st configsync.Status) {
	const sec = "Config from GitHub"
	if d.o.offline {
		return
	}
	if d.cfgBytes == nil {
		return // unreadable: already in NeedRoot
	}
	tok := d.syncToken()
	if tok == "" {
		if !d.root {
			d.skip("drift from GitHub")
		}
		return
	}
	rest, err := gh.NewREST(tok)
	if err != nil {
		return
	}
	owner, name, _ := strings.Cut(st.Repo, "/")
	ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
	defer cancel()
	head, err := rest.CommitSHA(ctx, owner, name, st.Ref)
	if err != nil {
		d.add(sec, "Drift", lvWarn, "can't read "+st.Repo+": "+err.Error(),
			&doctorFix{Text: "Link GitHub again", Command: "runner-warden config source", argv: d.self("config", "source")})
		return
	}
	at := st.Commit
	if at == "" {
		at = head
	}
	if head != st.Commit && head != st.Rejected {
		d.add(sec, "Behind", lvWarn, fmt.Sprintf("GitHub is at %s, this host runs %s: the next check applies it", configsync.Short(head), orNone(configsync.Short(st.Commit))),
			&doctorFix{Text: "Check GitHub now", Command: "runner-warden config sync", argv: d.self("config", "sync")})
	}
	want, _, err := rest.GetFile(ctx, owner, name, st.Path, at)
	if err != nil {
		d.add(sec, "Drift", lvWarn, "can't read "+st.Path+" at "+configsync.Short(at)+": "+err.Error(), nil)
		return
	}
	diff := configsync.Diff(string(want), string(d.cfgBytes))
	if diff == "" {
		d.add(sec, "Drift", lvOK, "config.toml matches "+st.Path+" at "+configsync.Short(at), nil)
		return
	}
	lines := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	if len(lines) > 12 {
		lines = append(lines[:12], fmt.Sprintf("… %d more lines", len(lines)-12))
	}
	d.add(sec, "Drift", lvWarn, "config.toml was edited on this host since "+configsync.Short(at)+": the next change in GitHub replaces it (put the edit in GitHub to keep it)", nil, lines...)
}

// syncToken is the token config sync reads GitHub with, as the service
// picks it: config-source.toml's token_file, the GitHub link, the
// instance's token.
func (d *doc) syncToken() string {
	if src, _ := configsync.LoadSource(d.inst); src != nil && src.TokenFile != "" {
		t, _ := gh.Token(src.TokenFile)
		return t
	}
	if t := ghlink.Token(d.inst); t != "" {
		return t
	}
	if d.cfg != nil {
		t, _ := gh.Token(d.cfg.GitHub.TokenFile)
		return t
	}
	return ""
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func orNone(s string) string {
	if s == "" {
		return "the local config"
	}
	return s
}

// ---- GitHub ----

func (d *doc) github() {
	if d.cfg == nil {
		return
	}
	d.instanceToken()
	d.githubLink()
	d.ghcr()
}

func (d *doc) instanceToken() {
	const sec = "GitHub"
	file := d.cfg.GitHub.TokenFile
	tok, err := gh.Token(file)
	switch {
	case errors.Is(err, fs.ErrPermission):
		d.skip("the GitHub token")
		return
	case errors.Is(err, gh.ErrTokenPerms):
		d.add(sec, "Token", lvFail, err.Error()+": the service refuses it",
			&doctorFix{Text: "Make the token file readable by root only", Command: "sudo chmod 600 " + file, Root: true, argv: []string{"chmod", "600", file}})
		return
	case err != nil:
		d.add(sec, "Token", lvFail, err.Error(), &doctorFix{Text: "Write a token", Command: "gh auth token | sudo tee " + file + " >/dev/null && sudo chmod 600 " + file})
		return
	}
	if d.o.offline {
		d.add(sec, "Token", lvOK, file, nil)
		return
	}
	scopes, err := tokenScopes(d.ctx, tok)
	if err != nil {
		l := lvWarn
		if strings.Contains(err.Error(), "401") {
			l = lvFail
			err = errors.New("GitHub refuses it (expired or revoked)")
		}
		d.add(sec, "Token", l, file+": "+err.Error(), &doctorFix{Text: "Write a new token", Command: "gh auth token | sudo tee " + file + " >/dev/null"})
		return
	}
	need := []string{"repo"}
	for _, t := range d.cfg.Targets {
		if t.Org != "" {
			need = append(need, "admin:org")
			break
		}
	}
	l, detail := judgeScopes(scopes, need, []string{"workflow"})
	d.add(sec, "Token", l, file+": "+detail, nil)
}

// judgeScopes checks a classic token's scopes; fine-grained tokens list
// none, so they pass with a note.
func judgeScopes(have, need, want []string) (level, string) {
	if slices.Contains(have, gh.ScopesUnknown) {
		return lvOK, "fine-grained token (GitHub doesn't list its permissions)"
	}
	missing := ghlink.MissingOf(have, need)
	if len(missing) > 0 {
		return lvFail, "missing scopes " + strings.Join(missing, ", ") + " (has " + orNoneList(have) + ")"
	}
	if m := ghlink.MissingOf(have, want); len(m) > 0 {
		return lvWarn, "scopes " + strings.Join(have, ", ") + "; without " + strings.Join(m, ", ") + " the label sweep can't update workflows"
	}
	return lvOK, "scopes " + strings.Join(have, ", ")
}

func orNoneList(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func tokenScopes(ctx context.Context, tok string) ([]string, error) {
	rest, err := gh.NewREST(tok)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return rest.TokenScopes(ctx)
}

func (d *doc) githubLink() {
	const sec = "GitHub"
	relink := &doctorFix{Text: "Link GitHub again", Command: "runner-warden config source", argv: d.self("config", "source")}
	l, err := ghlink.Load(d.inst)
	var info ghlink.Info
	switch {
	case errors.Is(err, fs.ErrPermission):
		if d.rep == nil || d.rep.GitHubLink == nil {
			d.skip("the GitHub sign-in")
			return
		}
		info = *d.rep.GitHubLink
	case err != nil:
		d.add(sec, "Sign-in", lvFail, err.Error(), relink)
		return
	case l == nil:
		d.add(sec, "Sign-in", lvInfo, "not linked: config sync and ghcr.io use github.token_file", nil)
		return
	default:
		info = l.Info()
	}
	if m := ghlink.Missing(info.Scopes); len(m) > 0 && !slices.Contains(info.Scopes, gh.ScopesUnknown) {
		d.add(sec, "Sign-in", lvWarn, "as "+info.Login+", without "+strings.Join(m, ", "), relink)
		return
	}
	if l != nil && !d.o.offline {
		if _, err := tokenScopes(d.ctx, l.Token); err != nil && strings.Contains(err.Error(), "401") {
			d.add(sec, "Sign-in", lvFail, "the sign-in as "+info.Login+" has expired or was revoked", relink)
			return
		}
	}
	d.add(sec, "Sign-in", lvOK, "as "+info.Login+" ("+info.Via+")", nil)
}

// ghcr checks that the images the config names on ghcr.io can be pulled
// with the sign-in the service uses for them.
func (d *doc) ghcr() {
	const sec = "GitHub"
	if d.cfg.GitHub.Registry == config.RegistryOff || d.o.offline {
		return
	}
	repos := ghcrRepos(d.cfg)
	if len(repos) == 0 {
		return
	}
	user, tok, via := "", "", ""
	store, err := registryauth.Load(config.RegistryAuthPath(d.inst))
	if errors.Is(err, fs.ErrPermission) {
		d.skip("ghcr.io pulls")
		return
	}
	if e, ok := store["ghcr.io"]; ok {
		user, tok, via = e.Username, e.Password, "registry login"
	} else if t := ghlink.Token(d.inst); t != "" {
		user, tok, via = "token", t, "the GitHub sign-in"
	} else if t, err := gh.Token(d.cfg.GitHub.TokenFile); err == nil {
		user, tok, via = "token", t, "github.token_file"
	}
	if tok == "" {
		d.skip("ghcr.io pulls")
		return
	}
	for _, r := range repos {
		code, err := ghcrPull(d.ctx, user, tok, r)
		switch {
		case err != nil:
			d.add(sec, "ghcr.io", lvWarn, "can't reach ghcr.io: "+err.Error(), nil)
			return
		case code == http.StatusOK:
			d.add(sec, "ghcr.io", lvOK, "can pull "+r+" with "+via, nil)
		default:
			d.add(sec, "ghcr.io", lvFail, fmt.Sprintf("can't pull %s with %s (HTTP %d): it needs read:packages and access to the package", r, via, code),
				&doctorFix{Text: "Link GitHub again", Command: "runner-warden config source", argv: d.self("config", "source")})
		}
	}
}

// ghcrRepos are the ghcr.io repositories the config pulls from.
func ghcrRepos(cfg *config.Config) []string {
	refs := []string{cfg.Linux.Image, cfg.Linux.Base}
	for _, c := range cfg.Costs {
		refs = append(refs, c.Image)
	}
	var out []string
	for _, r := range refs {
		if registryauth.HostOf(r) != "ghcr.io" {
			continue
		}
		repo := strings.TrimPrefix(r, "ghcr.io/")
		if i := strings.Index(repo, "@"); i >= 0 {
			repo = repo[:i]
		}
		if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
			repo = repo[:i]
		}
		if !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}
	return out
}

// ghcrPull asks ghcr.io for a pull token for repo, as docker pull does.
func ghcrPull(ctx context.Context, user, tok, repo string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ghcr.io/token?service=ghcr.io&scope=repository:"+repo+":pull", nil)
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(user, tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// ---- this host ----

func (d *doc) thisHost() {
	const sec = "This host"
	for _, r := range preflight(d.ctx, d.cfg, false) {
		switch r.Name {
		case "root", "token", "disk":
			continue
		case "docker":
			if r.Level == fail && strings.Contains(r.Detail, "permission denied") {
				d.skip("Docker")
				continue
			}
		}
		l := map[checkLevel]level{ok: lvOK, warn: lvWarn, fail: lvFail}[r.Level]
		name := r.Name
		if name == "docker" {
			name = "Docker"
		}
		d.add(sec, name, l, r.Detail, nil)
	}
	d.dockerDisk()
	if d.cfg != nil {
		if free, size, err := diskFree(existingDir(d.cfg.StateDir)); err == nil {
			l := lvOK
			if size > 0 && free*100/size < 10 {
				l = lvWarn
			}
			d.add(sec, "State disk", l, fmt.Sprintf("%s free of %s on %s", clikit.Size(free), clikit.Size(size), existingDir(d.cfg.StateDir)), nil)
		}
	}
}

// dockerDisk compares Docker's disk with the image clean-up watermark.
func (d *doc) dockerDisk() {
	const sec = "This host"
	sock := "/var/run/docker.sock"
	if d.cfg != nil {
		sock = d.cfg.Linux.DockerSocket
	}
	dc, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+sock), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return
	}
	defer func() { _ = dc.Close() }()
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	info, err := dc.Info(ctx)
	cancel()
	if err != nil || info.DockerRootDir == "" {
		return
	}
	free, size, err := diskFree(info.DockerRootDir)
	if err != nil || size == 0 {
		return
	}
	usedPct := int((size - free) * 100 / size)
	mark := 85
	if d.cfg != nil && d.cfg.ImageGC.HighWatermark > 0 {
		mark = d.cfg.ImageGC.HighWatermark
	}
	detail := fmt.Sprintf("%s free of %s on %s (%d%% used; image clean-up starts at %d%%)", clikit.Size(free), clikit.Size(size), info.DockerRootDir, usedPct, mark)
	cleanup := &doctorFix{Text: "Free disk space", Command: "runner-warden cleanup", argv: d.self("cleanup")}
	switch {
	case free < 10<<30 || usedPct >= 95:
		d.add(sec, "Docker disk", lvFail, detail, cleanup)
	case usedPct >= mark:
		d.add(sec, "Docker disk", lvWarn, detail, cleanup)
	default:
		d.add(sec, "Docker disk", lvOK, detail, nil)
	}
}

// ---- linked hosts ----

func (d *doc) linkedHosts() {
	const sec = "Linked hosts"
	if d.cfg == nil {
		return
	}
	c := d.cfg
	if len(c.Linux.Hosts)+len(c.MacOS.Hosts)+len(c.Windows.Hosts) == 0 {
		return
	}
	want := version
	if d.rep != nil && d.rep.Version != "" {
		want = d.rep.Version
	}
	type job struct {
		name string
		run  func() []finding
	}
	var jobs []job
	for _, h := range c.Linux.Hosts {
		jobs = append(jobs, job{h.Name, func() []finding { return d.linuxHost(h, want) }})
	}
	for _, h := range c.MacOS.Hosts {
		jobs = append(jobs, job{h.Name, func() []finding { return d.macHost(h) }})
	}
	for _, h := range c.Windows.Hosts {
		jobs = append(jobs, job{h.Name, func() []finding { return d.windowsHost(h) }})
	}
	results := make([][]finding, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = j.run()
		}()
	}
	wg.Wait()
	for _, fs := range results {
		for _, f := range fs {
			f.Section = sec
			d.add(f.Section, f.Name, f.Level, f.Detail, f.Fix, f.More...)
		}
	}
}

// reach is what the service last saw of a host, or what this run can
// learn without root.
func (d *doc) reach(sel func(*daemon.StatusReport) map[string]bool, name, what string) (finding, bool) {
	if d.rep == nil {
		d.skip("SSH to linked hosts")
		return finding{Name: name, Level: lvInfo, Detail: what + ": unknown while the service is down"}, false
	}
	if sel(d.rep)[name] {
		return finding{Name: name, Level: lvOK, Detail: what + ": the service reaches it"}, true
	}
	return finding{Name: name, Level: lvFail, Detail: what + ": the service can't reach it (" + d.unit() + " logs say why: runner-warden logs --grep " + name + ")"}, false
}

func (d *doc) commander(addr, user, keyFile, known string) (hostsetup.Commander, error) {
	b, err := os.ReadFile(keyFile) //nolint:gosec // the instance's SSH key, from the root-owned config
	if err != nil {
		return nil, fmt.Errorf("SSH key %s: %w", keyFile, err)
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("SSH key %s: %w", keyFile, err)
	}
	if _, err := os.Stat(known); err != nil {
		return nil, fmt.Errorf("never connected (no %s): the service connects first", known)
	}
	return winvm.NewSSHCommander(winvm.SSHConfig{Addr: addr, User: user, Signer: signer, KnownHosts: known, DialTimeout: 8 * time.Second}), nil
}

func (d *doc) linuxHost(h config.LinuxHost, want string) []finding {
	kind := "Linux"
	if strings.HasPrefix(h.Exec, "wsl ") {
		kind = "WSL"
	}
	what := kind + " " + h.Address
	if !d.root {
		f, _ := d.reach(linuxReach, h.Name, what)
		return []finding{f}
	}
	c, err := d.commander(h.SSHAddr(), h.SSHUser, d.cfg.Linux.SSHKeyFile, filepath.Join(d.cfg.StateDir, "linux", h.Name, "known_hosts"))
	if err != nil {
		return []finding{{Name: h.Name, Level: lvFail, Detail: what + ": " + err.Error()}}
	}
	ctx, cancel := context.WithTimeout(d.ctx, 25*time.Second)
	defer cancel()
	script := `echo "rw:$(` + h.Binary + ` version --short 2>/dev/null || echo missing)"
echo "mem:$(awk '/^MemTotal:/{print $2*1024}' /proc/meminfo)"
echo "disk:$(df -PB1 /var/lib/docker 2>/dev/null | awk 'NR==2{print $4, $2}')"
echo "docker:$(docker info --format '{{.ServerVersion}}' 2>/dev/null || echo down)"
`
	out, errs, code, err := c.Command(ctx, h.Exec+" sh -s", script)
	if err != nil || code != 0 {
		if err == nil {
			err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(errs))
		}
		return []finding{{Name: h.Name, Level: lvFail, Detail: what + ": can't run commands over SSH: " + err.Error()}}
	}
	p := parseLinuxProbe(out)
	return judgeLinuxHost(h, what, want, p, d.self("cleanup"))
}

// linuxProbe is what one SSH round to a linked Linux host found.
type linuxProbe struct {
	Version   string // "" when runner-warden is not installed
	Mem       int64
	DiskFree  int64
	DiskSize  int64
	DockerUp  bool
	DockerVer string
}

func parseLinuxProbe(out string) linuxProbe {
	var p linuxProbe
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "rw":
			if f := strings.Fields(v); len(f) >= 2 && f[0] == "runner-warden" {
				p.Version = f[1]
			}
		case "mem":
			p.Mem, _ = strconv.ParseInt(v, 10, 64)
		case "disk":
			if f := strings.Fields(v); len(f) == 2 {
				p.DiskFree, _ = strconv.ParseInt(f[0], 10, 64)
				p.DiskSize, _ = strconv.ParseInt(f[1], 10, 64)
			}
		case "docker":
			p.DockerUp = v != "" && v != "down"
			if p.DockerUp {
				p.DockerVer = v
			}
		}
	}
	return p
}

func judgeLinuxHost(h config.LinuxHost, what, want string, p linuxProbe, cleanup []string) []finding {
	var fs []finding
	add := func(l level, detail string, fix *doctorFix) {
		fs = append(fs, finding{Name: h.Name, Level: l, Detail: detail, Fix: fix})
	}
	ver := "runner-warden " + p.Version
	switch {
	case p.Version == "":
		ver = "runner-warden not installed yet (the service installs it when it connects)"
	case strings.TrimPrefix(p.Version, "v") != strings.TrimPrefix(want, "v") && want != "dev":
		add(lvWarn, fmt.Sprintf("runs runner-warden %s, the service %s: the service replaces it when it next connects", p.Version, want), nil)
	}
	if !p.DockerUp {
		add(lvFail, "Docker is not running there", nil)
	}
	if b := int64(h.MemoryBudget); b > 0 && p.Mem > 0 {
		if l, detail := judgeMemoryBudget(b, p.Mem); l != lvOK {
			add(l, "memory_budget "+detail, nil)
		}
	}
	if p.DiskSize > 0 && (p.DiskFree < 10<<30 || p.DiskFree*100/p.DiskSize < 10) {
		add(lvWarn, fmt.Sprintf("only %s free of %s for Docker", clikit.Size(p.DiskFree), clikit.Size(p.DiskSize)),
			&doctorFix{Text: "Free disk space", Command: "runner-warden cleanup", argv: cleanup})
	}
	summary := what + ": " + ver
	if p.DockerUp {
		summary += ", Docker " + p.DockerVer
	}
	if p.DiskSize > 0 {
		summary += ", " + clikit.Size(p.DiskFree) + " free"
	}
	return append([]finding{{Name: h.Name, Level: lvOK, Detail: summary}}, fs...)
}

func (d *doc) macHost(h config.MacHost) []finding {
	what := "Mac " + h.Address
	var fs []finding
	if !d.root {
		f, _ := d.reach(macReach, h.Name, what)
		fs = append(fs, f)
	} else if c, err := d.commander(h.SSHAddr(), h.SSHUser, d.cfg.MacOS.SSHKeyFile, filepath.Join(d.cfg.StateDir, "macos", h.Name, "known_hosts")); err != nil {
		fs = append(fs, finding{Name: h.Name, Level: lvFail, Detail: what + ": " + err.Error()})
	} else {
		ctx, cancel := context.WithTimeout(d.ctx, 25*time.Second)
		vms, err := hostsetup.TartVMs(ctx, c, h.Tart)
		cancel()
		switch {
		case err != nil:
			fs = append(fs, finding{Name: h.Name, Level: lvFail, Detail: what + ": tart list failed: " + err.Error()})
		default:
			i := slices.IndexFunc(vms, func(v hostsetup.TartVM) bool { return v.Name == h.VM })
			switch {
			case i < 0:
				fs = append(fs, finding{Name: h.Name, Level: lvFail, Detail: what + ": tart has no VM named " + h.VM})
			case !vms[i].Running:
				fs = append(fs, finding{Name: h.Name, Level: lvFail, Detail: what + ": VM " + h.VM + " is not running (tart run " + h.VM + " --no-graphics)"})
			default:
				fs = append(fs, finding{Name: h.Name, Level: lvOK, Detail: what + ": VM " + h.VM + " is running"})
			}
		}
	}
	if d.rep != nil {
		for _, disk := range d.rep.MacDisks {
			if disk.Host == h.Name {
				fs = append(fs, judgeMacDisk(disk, d.self("mac", "cleanup", h.Name))...)
			}
		}
	}
	return fs
}

// judgeMacDisk reads what the service last measured on a Mac.
func judgeMacDisk(disk macDisk, cleanup []string) []finding {
	var fs []finding
	add := func(l level, detail string, fix *doctorFix) {
		fs = append(fs, finding{Name: disk.Host, Level: l, Detail: detail, Fix: fix})
	}
	fix := &doctorFix{Text: "Clean up " + disk.Host, Command: strings.Join(append([]string{"runner-warden"}, cleanup[1:]...), " "), argv: cleanup}
	low := false
	if disk.GuestFree >= 0 && disk.MinGuestFree > 0 && disk.GuestFree < disk.MinGuestFree {
		low = true
		add(lvFail, fmt.Sprintf("the VM's disk has %s free, it needs %s to take jobs", clikit.Size(disk.GuestFree), clikit.Size(disk.MinGuestFree)), fix)
	}
	if disk.HostFree >= 0 && disk.MinHostFree > 0 && disk.HostFree < disk.MinHostFree {
		low = true
		add(lvFail, fmt.Sprintf("the Mac's disk has %s free, it needs %s to take jobs", clikit.Size(disk.HostFree), clikit.Size(disk.MinHostFree)), fix)
	}
	if disk.Paused != "" && !low {
		add(lvWarn, "takes no jobs: "+disk.Paused, fix)
	}
	if disk.ToolCacheMax > 0 && disk.ToolCache > disk.ToolCacheMax {
		add(lvWarn, fmt.Sprintf("tool cache %s is over its %s budget (trimmed between jobs)", clikit.Size(disk.ToolCache), clikit.Size(disk.ToolCacheMax)), nil)
	}
	if len(disk.Unused) > 0 {
		add(lvInfo, fmt.Sprintf("%s tart VMs here aren't used by runner-warden (runner-warden cleanup can delete them, asking for each)", strconv.Itoa(len(disk.Unused))), nil)
	}
	if len(fs) == 0 || (!low && disk.Paused == "") {
		s := "disks: "
		if disk.GuestFree >= 0 {
			s += clikit.Size(disk.GuestFree) + " free in the VM, "
		}
		if disk.HostFree >= 0 {
			s += clikit.Size(disk.HostFree) + " free on the Mac"
		}
		if disk.ToolCacheMax > 0 && disk.ToolCache >= 0 {
			s += fmt.Sprintf(", tool cache %s of %s", clikit.Size(disk.ToolCache), clikit.Size(disk.ToolCacheMax))
		}
		fs = append([]finding{{Name: disk.Host, Level: lvOK, Detail: strings.TrimSuffix(s, ", ")}}, fs...)
	}
	return fs
}

func (d *doc) windowsHost(h config.WindowsHost) []finding {
	what := "Windows " + h.Address
	if !d.root {
		f, _ := d.reach(windowsReach, h.Name, what)
		return []finding{f}
	}
	c, err := d.commander(h.SSHAddr(), h.SSHUser, d.cfg.Windows.SSHKeyFile, filepath.Join(d.cfg.StateDir, "windows", h.Name, "known_hosts"))
	if err != nil {
		return []finding{{Name: h.Name, Level: lvFail, Detail: what + ": " + err.Error()}}
	}
	ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
	defer cancel()
	out, _, code, err := c.Command(ctx, "echo ok", "")
	if err != nil || code != 0 || !bytes.Contains([]byte(out), []byte("ok")) {
		if err == nil {
			err = fmt.Errorf("exit %d", code)
		}
		return []finding{{Name: h.Name, Level: lvFail, Detail: what + ": SSH failed: " + err.Error()}}
	}
	return []finding{{Name: h.Name, Level: lvOK, Detail: what + ": SSH works"}}
}

func linuxReach(r *daemon.StatusReport) map[string]bool   { return r.LinuxHosts }
func macReach(r *daemon.StatusReport) map[string]bool     { return r.MacHosts }
func windowsReach(r *daemon.StatusReport) map[string]bool { return r.WindowsHosts }

// macDisk is what the service last measured on a Mac.
type macDisk = core.HostDisk

// ---- release ----

func (d *doc) release() {
	const sec = "Release"
	if d.o.offline || version == "dev" {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, 8*time.Second)
	defer cancel()
	tag, err := latestTag(ctx)
	if err != nil {
		d.add(sec, "Latest", lvInfo, "can't look up the latest release: "+err.Error(), nil)
		return
	}
	if strings.TrimPrefix(tag, "v") == strings.TrimPrefix(version, "v") {
		d.add(sec, "Latest", lvOK, "this CLI is the latest release ("+tag+")", nil)
		return
	}
	d.add(sec, "Latest", lvWarn, tag+" is out, this CLI is "+version,
		&doctorFix{Text: "Update to " + tag, Command: "runner-warden update", argv: d.self("update")})
}
