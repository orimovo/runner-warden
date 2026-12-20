package winvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
)

// packageTimeout bounds one member's installs (Visual Studio takes a while).
const packageTimeout = 90 * time.Minute

// packagesVerifyEvery is how often an idle member's windows.package set is
// checked again, so a package whose check path went missing is reinstalled.
const packagesVerifyEvery = 30 * time.Minute

// packagesKey changes whenever windows.package does.
func packagesKey(ps []config.WindowsPackage) string {
	h := sha256.New()
	for _, p := range ps {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00", p.ID, p.Override, p.URL, p.SHA256, p.Args, p.Check)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// packagesScript installs each package that is missing: one with a url by
// downloading and running its installer once its SHA-256 matches, the rest
// through winget. One line per package: "present <id>", "installed <id>" or
// "failed <id> <reason>". It runs winget.exe from its install dir: the
// "winget" on PATH is a Store app alias, which a non-interactive SSH or task
// session cannot start ("Access is denied").
func packagesScript(ps []config.WindowsPackage) string {
	var b strings.Builder
	b.WriteString("$ProgressPreference='SilentlyContinue'\n$pkgs = @(\n")
	for _, p := range ps {
		fmt.Fprintf(&b, "  @{ id = '%s'; ov = '%s'; url = '%s'; sha = '%s'; args = '%s'; check = '%s' }\n",
			p.ID, p.Override, p.URL, p.SHA256, p.Args, p.Check)
	}
	b.WriteString(`)
$wg = Get-ChildItem "$env:ProgramFiles\WindowsApps\Microsoft.DesktopAppInstaller_*__8wekyb3d8bbwe\winget.exe" -ErrorAction SilentlyContinue |
  Sort-Object { try { [version](($_.Directory.Name -split '_')[1]) } catch { [version]'0.0' } } -Descending |
  Select-Object -First 1 -ExpandProperty FullName
if (-not $wg) { $wg = 'winget' }
function Invoke-Winget([string[]]$a) {
  $ErrorActionPreference = 'Stop'
  try { & $wg @a *> $null; if ($null -eq $LASTEXITCODE) { 'no-exit-code' } else { $LASTEXITCODE } }
  catch { 'cannot-start' }
}
# A direct package: present when check exists; otherwise download, verify the
# digest and run the installer. 3010 is success that wants a reboot.
function Install-Direct($p) {
  $check = [Environment]::ExpandEnvironmentVariables($p.check)
  if (Test-Path -LiteralPath $check) { return "present $($p.id)" }
  # Keep the installer's own file name, in a folder of its own: some
  # installers pick what they do from it (rustup-init.exe renamed is taken
  # for a rustup proxy and exits 1).
  $name = [IO.Path]::GetFileName([uri]::UnescapeDataString(([uri]$p.url).AbsolutePath))
  $ext = [IO.Path]::GetExtension($name)
  if ($ext -ne '.msi' -and $ext -ne '.exe') { $ext = '.exe'; $name = $p.id + $ext }
  $d = Join-Path ([IO.Path]::GetTempPath()) ("rw-pkg-" + $p.id)
  $f = Join-Path $d $name
  try {
    New-Item -ItemType Directory -Force -Path $d -ErrorAction SilentlyContinue | Out-Null
    try { Invoke-WebRequest -UseBasicParsing -Uri $p.url -OutFile $f -ErrorAction Stop } catch { return "failed $($p.id) download" }
    if ((Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash -ne $p.sha) { return "failed $($p.id) sha256-mismatch" }
    try {
      if ($ext -eq '.msi') {
        $al = @('/i', '"' + $f + '"', '/qn', '/norestart')
        if ($p.args) { $al += $p.args }
        $proc = Start-Process -FilePath msiexec.exe -ArgumentList $al -Wait -PassThru -ErrorAction Stop
      } elseif ($p.args) {
        $proc = Start-Process -FilePath $f -ArgumentList $p.args -Wait -PassThru -ErrorAction Stop
      } else {
        $proc = Start-Process -FilePath $f -Wait -PassThru -ErrorAction Stop
      }
    } catch { return "failed $($p.id) cannot-start" }
    if ($proc.ExitCode -ne 0 -and $proc.ExitCode -ne 3010) { return "failed $($p.id) exit-$($proc.ExitCode)" }
    if (-not (Test-Path -LiteralPath $check)) { return "failed $($p.id) check-missing" }
    return "installed $($p.id)"
  } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue }
}
foreach ($p in $pkgs) {
  if ($p.url) { Install-Direct $p; continue }
  if ((Invoke-Winget @('list', '--id', $p.id, '-e', '--accept-source-agreements', '--disable-interactivity')) -eq 0) { "present $($p.id)"; continue }
  $a = @('install', '--id', $p.id, '-e', '--silent', '--accept-package-agreements', '--accept-source-agreements', '--disable-interactivity')
  if ($p.ov) { $a += @('--override', $p.ov) }
  $rc = Invoke-Winget $a
  # 0x8A15002B: already installed (winget did not list it).
  if ($rc -eq 0 -or $rc -eq -1978335189) { "installed $($p.id)" } else { "failed $($p.id) $rc" }
}
`)
	return b.String()
}

// PackagesPending lists up VMs and reachable hosts whose windows.package set
// changed since it was last ensured, or is due its periodic check while idle,
// and whose retry after a failure is due. A host waits for its setup first.
func (p *Pool) PackagesPending() []string {
	ps := p.basePackages()
	if len(ps) == 0 {
		return nil
	}
	key := packagesKey(ps)
	p.mu.Lock()
	var cand []string
	for _, name := range p.order {
		if !p.up[name] || !p.setUpLocked(name) {
			continue
		}
		stale := p.pkgDone[name] != key
		if stale || (!p.busyLocked(name) && p.now().Sub(p.pkgChecked[name]) >= packagesVerifyEvery) {
			cand = append(cand, name)
		}
	}
	p.mu.Unlock()
	var out []string
	for _, name := range cand {
		if p.repairs.Due(name, core.StepPackages) {
			out = append(out, name)
		}
	}
	return out
}

// NeedsPackages reports whether vm's windows.package set is not ensured yet.
func (p *Pool) NeedsPackages(vm string) bool {
	ps := p.basePackages()
	if len(ps) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pkgDone[vm] != packagesKey(ps)
}

// packagesDue reports whether vm's set changed or is due its periodic check.
func (p *Pool) packagesDue(vm string) bool {
	ps := p.basePackages()
	if len(ps) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pkgDone[vm] != packagesKey(ps) || p.now().Sub(p.pkgChecked[vm]) >= packagesVerifyEvery
}

// recheckPackages makes vm's windows.package set due for a check now: a job
// found a tool missing that a package may provide.
func (p *Pool) recheckPackages(vm string) {
	p.mu.Lock()
	delete(p.pkgChecked, vm)
	p.mu.Unlock()
}

// EnsurePackages installs the windows.package entries vm lacks. It returns
// what it installed; a failed install is an error, shown in status and
// retried with backoff. Calls are serialised, so a start waiting for packages
// and the background loop never install the same thing twice at once.
func (p *Pool) EnsurePackages(ctx context.Context, vm string) ([]string, error) {
	p.pkgMu.Lock()
	defer p.pkgMu.Unlock()
	if !p.packagesDue(vm) || !p.repairs.Due(vm, core.StepPackages) {
		return nil, nil
	}
	v, err := p.vm(vm)
	if err != nil {
		return nil, err
	}
	p.repairs.Start(vm, core.Windows, core.StepPackages)
	installed, err := p.installPackages(ctx, v)
	p.repairs.Done(vm, core.Windows, core.StepPackages, err)
	return installed, err
}

func (p *Pool) installPackages(ctx context.Context, v config.WindowsVM) ([]string, error) {
	ps := p.basePackages()
	installed, err := p.runPackages(ctx, v, ps)
	if err != nil {
		return installed, err
	}
	p.mu.Lock()
	p.pkgDone[v.Name] = packagesKey(ps)
	p.pkgChecked[v.Name] = p.now()
	p.mu.Unlock()
	return installed, nil
}

// basePackages are the windows.package entries every member gets.
func (p *Pool) basePackages() []config.WindowsPackage {
	var out []config.WindowsPackage
	for _, pk := range p.cfg.Windows.Packages {
		if !pk.OnDemand {
			out = append(out, pk)
		}
	}
	return out
}

// runPackages runs the installer for ps and reports what it installed; any
// package that failed makes it an error.
func (p *Pool) runPackages(ctx context.Context, v config.WindowsVM, ps []config.WindowsPackage) ([]string, error) {
	out, err := p.runScript(ctx, v, packagesScript(ps), "", packageTimeout)
	if err != nil {
		return nil, err
	}
	var installed, failed []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) >= 2 && f[0] == "installed":
			installed = append(installed, f[1])
		case len(f) >= 2 && f[0] == "failed":
			failed = append(failed, strings.Join(f[1:], " "))
		}
	}
	if len(failed) > 0 {
		return installed, fmt.Errorf("package install failed on %s: %s", v.Name, strings.Join(failed, ", "))
	}
	return installed, nil
}

// ensureTools installs the windows.package entries the job's repo names
// (tools.windows) before its runner starts, unless they were found or
// installed on vm in the last packagesVerifyEvery. Unknown names are logged
// and skipped; a failure never fails the job, which can install it itself.
func (p *Pool) ensureTools(ctx context.Context, v config.WindowsVM, names []string) {
	if len(names) == 0 {
		return
	}
	byName := map[string]config.WindowsPackage{}
	for _, pk := range p.cfg.Windows.Packages {
		byName[pk.RepoName()] = pk
	}
	p.pkgMu.Lock()
	defer p.pkgMu.Unlock()
	var want []config.WindowsPackage
	p.mu.Lock()
	for _, n := range names {
		pk, ok := byName[n]
		switch {
		case !ok:
			p.log.Warn("repo names a windows tool the host config does not list", "vm", v.Name, "tool", n)
		case p.now().Sub(p.toolsAt[v.Name][pk.ID]) < packagesVerifyEvery:
		default:
			want = append(want, pk)
		}
	}
	p.mu.Unlock()
	if len(want) == 0 {
		return
	}
	end, ok := p.cfg.Guard.Begin("windows repo tools")
	if !ok {
		return // a restart is waiting; the job installs them itself
	}
	defer end()
	installed, err := p.runPackages(ctx, v, want)
	failed := map[string]bool{}
	if err != nil {
		p.log.Warn("repo tools install failed, the job installs them", "vm", v.Name, "error", err.Error())
		for _, pk := range want {
			failed[pk.ID] = !slices.Contains(installed, pk.ID)
		}
	} else if len(installed) > 0 {
		p.log.Info("repo tools installed", "vm", v.Name, "packages", installed)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.toolsAt[v.Name] == nil {
		p.toolsAt[v.Name] = map[string]time.Time{}
	}
	for _, pk := range want {
		if !failed[pk.ID] {
			p.toolsAt[v.Name][pk.ID] = p.now()
		}
	}
}
