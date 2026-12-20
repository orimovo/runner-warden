package winvm

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/autocache"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
	"github.com/orimovo/runner-warden/internal/toolchain"
)

// rustPruneEvery spaces the toolchain prunes of one machine.
const rustPruneEvery = 24 * time.Hour

// rustPrelude finds the SSH user's rustup and its home.
const rustPrelude = `$ErrorActionPreference='Continue'
$ProgressPreference='SilentlyContinue'
$rustup=Join-Path $env:USERPROFILE '.cargo\bin\rustup.exe'
if (-not (Test-Path -LiteralPath $rustup)) { $c=Get-Command rustup.exe -ErrorAction SilentlyContinue; if ($c) { $rustup=$c.Source } else { $rustup='' } }
$rh=$env:RUSTUP_HOME
if (-not $rh) { $rh=Join-Path $env:USERPROFILE '.rustup' }
$ready=Join-Path $rh '.rw-ready'
$tc=Join-Path $rh 'toolchains'
# The toolchain dirs of one channel: "<channel>-<host triple>".
function Get-RwToolchains($c) { @(Get-ChildItem -LiteralPath $tc -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -match ('^' + [regex]::Escape($c) + '-(x86_64|aarch64|i686)-') }) }
`

// rustInstallScript installs the pinned toolchain unless the marker says it is
// there. A marker's first line is the channel; the rest name the toolchain
// dirs that installing created: only those are ever pruned.
func rustInstallScript(r core.RustPin) string {
	args := make([]string, len(r.Args))
	for i, a := range r.Args {
		args[i] = psq(a)
	}
	return rustPrelude + `if (-not $rustup) { 'rw-rust=no-rustup'; exit 0 }
$ch=` + psq(r.Channel) + `
$m=Join-Path $ready ` + psq(r.Key) + `
$before=@(Get-RwToolchains $ch | ForEach-Object { $_.Name })
if ($before.Count -gt 0 -and (Test-Path -LiteralPath $m)) { (Get-Item -LiteralPath $m).LastWriteTime=Get-Date; 'rw-rust=cached'; exit 0 }
$a=@(` + strings.Join(args, ", ") + `)
$log=& $rustup @a 2>&1
if ($LASTEXITCODE -ne 0) { [Console]::Error.WriteLine((($log | Select-Object -Last 5) -join ' | ')); exit 1 }
# Ours: what this install added, and what earlier markers of the channel own.
$own=@(Get-RwToolchains $ch | ForEach-Object { $_.Name } | Where-Object { $before -notcontains $_ })
foreach ($f in @(Get-ChildItem -LiteralPath $ready -File -ErrorAction SilentlyContinue)) { $l=@(Get-Content -LiteralPath $f.FullName); if ($l.Count -ge 2 -and $l[0] -eq $ch) { $own+=@($l | Select-Object -Skip 1 | Where-Object { $before -contains $_ }) } }
New-Item -ItemType Directory -Force -Path $ready | Out-Null
Set-Content -LiteralPath $m -Value (@($ch) + @($own | Select-Object -Unique)) -Encoding ascii
'rw-rust=installed'
`
}

// rustPruneScript removes toolchains we installed whose markers were not
// touched for autocache.RustupKeep, never the default one, and day-old
// leftovers in rustup's downloads and tmp.
var rustPruneScript = rustPrelude + `if (-not (Test-Path -LiteralPath $ready)) { exit 0 }
$cut=(Get-Date).AddDays(-` + strconv.Itoa(int(autocache.RustupKeep/(24*time.Hour))) + `)
$def=''; if ($rustup) { $def=([string](& $rustup default 2>$null) -split ' ')[0] }
$fresh=@(); $stale=@()
foreach ($f in @(Get-ChildItem -LiteralPath $ready -File)) {
  if ($f.LastWriteTime -lt $cut) { $stale+=$f } else { $fresh+=@(Get-Content -LiteralPath $f.FullName)[0] }
}
foreach ($f in $stale) {
  $l=@(Get-Content -LiteralPath $f.FullName)
  if ($l.Count -ge 2 -and $fresh -notcontains $l[0]) {
    foreach ($n in @($l | Select-Object -Skip 1)) {
      if ($n -notmatch '^[A-Za-z0-9_][A-Za-z0-9._-]*$' -or $n -eq $def) { continue }
      $d=Join-Path $tc $n
      if (-not (Test-Path -LiteralPath $d)) { continue }
      Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue
      Remove-Item -LiteralPath (Join-Path (Join-Path $rh 'update-hashes') $n) -Force -ErrorAction SilentlyContinue
      "removed=$n"
    }
  }
  Remove-Item -LiteralPath $f.FullName -Force -ErrorAction SilentlyContinue
}
$day=(Get-Date).AddDays(-1)
foreach ($n in 'downloads','tmp') { Get-ChildItem -LiteralPath (Join-Path $rh $n) -Force -ErrorAction SilentlyContinue | Where-Object { $_.LastWriteTime -lt $day } | Remove-Item -Recurse -Force -ErrorAction SilentlyContinue }
exit 0
`

// ensureRust installs the toolchain the job's repo pins before its runner
// starts, one install per machine at a time (parallel first uses of one
// rustup home collide). It never fails the job, which installs it itself.
func (p *Pool) ensureRust(ctx context.Context, v config.WindowsVM, r *core.RustPin) {
	if r == nil {
		return
	}
	out, err := p.rust.Ensure(ctx, v.Name, r.Key, func(ctx context.Context) (toolchain.Outcome, error) {
		s, err := p.runScript(ctx, v, rustInstallScript(*r), "", toolchain.InstallTimeout)
		if err != nil {
			return "", err
		}
		o := toolchain.ParseOutcome(s)
		if o == "" {
			return "", errors.New("unexpected rust install output")
		}
		return o, nil
	})
	switch {
	case err != nil:
		p.log.Warn("rust toolchain pre-install failed, the job installs it", "vm", v.Name, "channel", r.Channel, "error", err.Error())
	case out == toolchain.Installed:
		p.log.Info("rust toolchain installed", "vm", v.Name, "channel", r.Channel)
	case out == toolchain.NoRustup:
		// A package may provide rustup and its check path went missing:
		// check windows.package again on the next pass.
		p.recheckPackages(v.Name)
		p.log.Debug("no rustup, not pre-installing rust", "vm", v.Name)
	}
}

// PruneRust removes unused toolchains from each machine that is up and runs
// no job, once a day.
func (p *Pool) PruneRust(ctx context.Context) {
	p.mu.Lock()
	var due []string
	for _, name := range p.order {
		busy := p.claims[name] > 0 || slices.ContainsFunc(slices.Collect(maps.Values(p.runners)), func(r *runnerRec) bool { return r.VM == name })
		if p.up[name] && !busy && p.now().Sub(p.rustPruned[name]) >= rustPruneEvery {
			due = append(due, name)
		}
	}
	p.mu.Unlock()
	for _, name := range due {
		v, err := p.vm(name)
		if err != nil {
			continue
		}
		unlock, err := p.rust.Lock(ctx, name)
		if err != nil {
			return
		}
		out, err := p.runScript(ctx, v, rustPruneScript, "", cleanupTimeout)
		unlock()
		if err != nil {
			p.log.Warn("rust toolchain prune failed", "vm", name, "error", err.Error())
			continue
		}
		p.mu.Lock()
		if p.rustPruned == nil {
			p.rustPruned = map[string]time.Time{}
		}
		p.rustPruned[name] = p.now()
		p.mu.Unlock()
		if gone := removedToolchains(out); len(gone) > 0 {
			p.rust.Forget(name)
			p.log.Info("unused rust toolchains removed", "vm", name, "toolchains", gone)
		}
	}
}

func removedToolchains(out string) []string {
	var gone []string
	for _, f := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(f, "removed="); ok {
			gone = append(gone, v)
		}
	}
	return gone
}
