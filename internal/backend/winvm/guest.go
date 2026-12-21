package winvm

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// psq quotes s as a PowerShell single-quoted literal.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// winJoin joins Windows path elements with backslashes.
func winJoin(elem ...string) string {
	out := strings.TrimRight(elem[0], `\/`)
	for _, e := range elem[1:] {
		out += `\` + strings.Trim(e, `\/`)
	}
	return out
}

// TaskName is the Scheduled Task that runs one runner.
func TaskName(runner string) string { return "rw-" + runner }

const psPrelude = "$ErrorActionPreference='Stop'\n$ProgressPreference='SilentlyContinue'\n"

// runnerZipURL is the official release asset for a runner version.
func runnerZipURL(version string) string {
	return "https://github.com/actions/runner/releases/download/v" + version + "/actions-runner-win-x64-" + version + ".zip"
}

// ensureRunnerScript installs or upgrades the runner files in the guest.
func ensureRunnerScript(runnerDir, version string) string {
	return psPrelude + `[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12
$dir=` + psq(runnerDir) + `; $ver=` + psq(version) + `
$exe=Join-Path $dir 'bin\Runner.Listener.exe'
$have=''
if (Test-Path $exe) { $have=(Get-Item $exe).VersionInfo.FileVersion }
if ((Test-Path (Join-Path $dir 'run.cmd')) -and $have -and ($have -like "$ver*")) { 'runner=current'; exit 0 }
$zip=Join-Path $env:TEMP "actions-runner-$ver.zip"
$url=` + psq(runnerZipURL(version)) + `
for ($i=1; $i -le 3; $i++) { try { Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $zip; break } catch { if ($i -eq 3) { throw }; Start-Sleep 5 } }
New-Item -ItemType Directory -Force -Path $dir | Out-Null
Expand-Archive -LiteralPath $zip -DestinationPath $dir -Force
Remove-Item $zip -Force -ErrorAction SilentlyContinue
'runner=installed'
`
}

// jobPaths are the guest paths of one runner's job.
type jobPaths struct {
	Runner    string // runner name
	RunnerDir string // actions runner install
	WorkRoot  string // windows.work_dir
	KeepWork  bool   // the work folder is the slot's kept one (windows.keep_work)
	Slot      int    // the runner's job slot on its machine; 0/1 = the first
	OwnCargo  bool   // the job has its own CARGO_HOME: others may run beside it
}

func (j jobPaths) Dir() string { return winJoin(j.WorkRoot, j.Runner) }

// WorkFolder is where the runner checks repos out. By default it is inside
// the job dir and goes with it. With keep_work it is one folder per job slot
// that outlives jobs (no .rw-job marker, so the sweep keeps it): a checkout
// with `clean: false` then finds the last run's build output at the same path.
func (j jobPaths) WorkFolder() string {
	if j.KeepWork {
		return slotDir(winJoin(j.WorkRoot, "_work"), j.Slot)
	}
	return winJoin(j.Dir(), "_work")
}
func (j jobPaths) Cfg() string  { return winJoin(j.Dir(), "jit.cfg") }
func (j jobPaths) Cmd() string  { return winJoin(j.Dir(), "run-task.cmd") }
func (j jobPaths) Log() string  { return winJoin(j.Dir(), "runner.log") }
func (j jobPaths) Temp() string { return winJoin(j.Dir(), "tmp") }
func (j jobPaths) Diag() string { return winJoin(j.RunnerDir, "_diag") }
func (j jobPaths) Task() string { return TaskName(j.Runner) }

// ToolCache outlives jobs (no .rw-job marker, so the sweep keeps it): tools
// installed via the tool cache (Flutter, NuGet, setup-* actions) stay warm, as
// on a long-lived runner. One job runs per VM, so nothing shares it at once.
func (j jobPaths) ToolCache() string { return winJoin(j.WorkRoot, "_tool") }

// CargoHome is the job's own CARGO_HOME, with OwnCargo. Jobs clean the one they
// use: rust-cache empties its bin and prunes its registry before saving, which
// deleted the rustc another job was running. It is made for each job and goes
// with it, but its path is the slot's, not the runner's: rust-cache puts the
// path in its cache key, and builds in a kept work folder record it.
func (j jobPaths) CargoHome() string { return slotDir(winJoin(j.WorkRoot, "_cargo"), j.Slot) }

// cargoHomeSnippet makes CargoHome from the SSH user's: the programs (copies,
// never links, so nothing a job does to one reaches another) and the settings.
// Not the registry: it is many small files, and the user's goes stale now that
// jobs no longer fill it, so a job fetches or restores what it needs.
// RUSTUP_HOME, so the toolchains, stays shared. Without Rust it is empty.
// Like the user's profile, and unlike work_dir, other accounts cannot read it.
func (j jobPaths) cargoHomeSnippet() string {
	if !j.OwnCargo {
		return ""
	}
	return `$cargo=` + psq(j.CargoHome()) + `
for ($i=0; $i -lt 5 -and (Test-Path -LiteralPath $cargo); $i++) { if ($i) { Start-Sleep 1 }; Remove-Item -LiteralPath $cargo -Recurse -Force -ErrorAction SilentlyContinue }
if (Test-Path -LiteralPath $cargo) { throw 'the last job''s cargo home is still in use' }
New-Item -ItemType Directory -Force -Path $cargo | Out-Null
& icacls.exe $cargo /inheritance:r /grant:r ("$($env:USERNAME):(OI)(CI)(F)") 'SYSTEM:(OI)(CI)(F)' '*S-1-5-32-544:(OI)(CI)(F)' | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'cannot protect the cargo home' }
New-Item -ItemType Directory -Force -Path (Join-Path $cargo 'bin') | Out-Null
$from=$env:CARGO_HOME
if (-not $from) { $from=Join-Path $env:USERPROFILE '.cargo' }
foreach ($f in 'config','config.toml','credentials','credentials.toml','.crates.toml','.crates2.json') { Copy-Item -LiteralPath (Join-Path $from $f) -Destination $cargo -Force -ErrorAction SilentlyContinue }
Get-ChildItem -LiteralPath (Join-Path $from 'bin') -File -Force -ErrorAction SilentlyContinue | Copy-Item -Destination (Join-Path $cargo 'bin') -Force -ErrorAction SilentlyContinue
`
}

// taskCmd is run-task.cmd. The JIT config is read from its file into the
// runner's own input variable (no command-line length limit, nothing in a
// process listing) and the file is deleted before the runner starts.
func (j jobPaths) taskCmd() string {
	lines := []string{
		"@echo off",
		"setlocal DisableDelayedExpansion",
		`for /f "usebackq delims=" %%a in ("` + j.Cfg() + `") do set "ACTIONS_RUNNER_INPUT_JITCONFIG=%%a"`,
		`del /f /q "` + j.Cfg() + `"`,
		// The job's own TEMP: it goes with the job dir, and jobs sharing a
		// machine (or a person using it) never clean up each other's files.
		`set "TEMP=` + j.Temp() + `"`,
		`set "TMP=` + j.Temp() + `"`,
		`set "RUNNER_TOOL_CACHE=` + j.ToolCache() + `"`,
		`set "AGENT_TOOLSDIRECTORY=` + j.ToolCache() + `"`,
		// `shell: bash` must find Git Bash before WSL's System32\bash.exe,
		// as on GitHub's hosted images.
		`if exist "%ProgramFiles%\Git\bin\bash.exe" set "PATH=%ProgramFiles%\Git\bin;%PATH%"`,
	}
	if j.OwnCargo {
		lines = append(lines,
			`set "CARGO_HOME=`+j.CargoHome()+`"`,
			`set "PATH=`+winJoin(j.CargoHome(), "bin")+`;%PATH%"`)
	}
	return strings.Join(append(lines,
		`cd /d "`+j.RunnerDir+`"`,
		`call "`+winJoin(j.RunnerDir, "run.cmd")+`" > "`+j.Log()+`" 2>&1`,
	), "\n")
}

// killSnippet ends the task and kills the runner's process trees. Matches the
// runner's Listener/Worker under the runner dir, and any process whose command
// line mentions the job dir, its work folder or its own CARGO_HOME. $grace
// seconds are given before the force kill.
func (j jobPaths) killSnippet(graceSecs int) string {
	dirs := []string{psq(j.Dir()), psq(j.WorkFolder() + `\`)}
	if j.OwnCargo {
		dirs = append(dirs, psq(j.CargoHome()+`\`))
	}
	return `$tn=` + psq(j.Task()) + `; $dirs=@(` + strings.Join(dirs, ",") + `); $rd=` + psq(j.RunnerDir) + `
Stop-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
function Get-RwProcs {
  Get-CimInstance Win32_Process | Where-Object { $c=$_.CommandLine; $_.ProcessId -ne $PID -and (
    ($c -and @($dirs | Where-Object { $c.IndexOf($_,[StringComparison]::OrdinalIgnoreCase) -ge 0 }).Count) -or
    ($_.ExecutablePath -and $_.ExecutablePath.StartsWith($rd.TrimEnd('\') + '\',[StringComparison]::OrdinalIgnoreCase) -and @('Runner.Listener.exe','Runner.Worker.exe') -contains $_.Name)) }
}
for ($i=0; $i -lt ` + strconv.Itoa(graceSecs) + `; $i++) { if (-not @(Get-RwProcs).Count) { break }; Start-Sleep 1 }
foreach ($p in @(Get-RwProcs)) { & taskkill.exe /T /F /PID $p.ProcessId 2>&1 | Out-Null }
`
}

// cpuClassesSnippet sets $cls: each logical CPU's efficiency class, by CPU
// number. A higher class is a faster core that uses more power. It stays empty
// when Windows does not say, which makes all CPUs equal.
const cpuClassesSnippet = `$cls=@{}
try {
  Add-Type -Namespace RwNative -Name CpuSets -MemberDefinition '[DllImport("kernel32.dll")] public static extern bool GetSystemCpuSetInformation(byte[] info, int size, out int used, IntPtr process, int flags);'
  $buf=New-Object byte[] 16384; $used=0
  if ([RwNative.CpuSets]::GetSystemCpuSetInformation($buf, $buf.Length, [ref]$used, [IntPtr]::Zero, 0)) {
    # SYSTEM_CPU_SET_INFORMATION: size at 0, group at 12, CPU at 14, class at 18.
    for ($i=0; $i -lt $used; $i+=[BitConverter]::ToInt32($buf, $i)) { if ([BitConverter]::ToUInt16($buf, $i+12) -eq 0) { $cls[[int]$buf[$i+14]]=[int]$buf[$i+18] } }
  }
} catch { $cls=@{} }
`

// cpuMaskSnippet sets $mask to $cpus of the machine's $have CPUs: the most
// efficient first (their numbers follow no fixed order), then the last ones, so
// CPU 0 is used only when nothing else is left in its class.
const cpuMaskSnippet = `$mask=[uint64]0
foreach ($c in @(0..($have-1) | Sort-Object @{Expression={[int]$cls[$_]}}, @{Expression={$_}; Descending=$true} | Select-Object -First $cpus)) { $mask=$mask -bor ([uint64]1 -shl $c) }
`

// cpuLimitSnippet sets $arg (the task's cmd.exe arguments) and $pre (lines put
// before run-task.cmd's own). With cpus set, the runner starts with an affinity
// to that many CPUs, which every process of the job inherits. All jobs get the
// same CPUs, so the limit is for the machine, not per job. Cargo and nextest size
// themselves by the machine's CPU count, not by affinity, so they are told the
// number too. (NUMBER_OF_PROCESSORS cannot be set for a job: its processes see
// the machine's own value again.)
func cpuLimitSnippet(cmdPath string, cpus int) string {
	return `$arg='/d /c "' + ` + psq(cmdPath) + ` + '"'; $pre=@()
$cpus=` + strconv.Itoa(cpus) + `; $have=[Environment]::ProcessorCount
if ($cpus -gt 0 -and $cpus -lt $have) {
` + cpuClassesSnippet + cpuMaskSnippet + `$arg='/d /c start "" /b /wait /affinity {0:X} cmd.exe {1}' -f $mask, $arg
$pre=@('CARGO_BUILD_JOBS','NEXTEST_TEST_THREADS' | ForEach-Object { '@set "' + $_ + '=' + $cpus + '"' })
}
`
}

// startJobScript prepares the job dir, writes the JIT config (from stdin) and
// starts the one-shot Scheduled Task. The runner is not an SSH child.
// shared hosts run several jobs at once: only this slot's leftover runner
// processes are swept there; other jobs' tasks and dirs stay (runner-warden
// cleans those up itself). cpus limits the machine's jobs; 0 = no limit.
func startJobScript(j jobPaths, logon string, shared bool, cpus int) string {
	sweep := `# sweep leftovers of earlier jobs (one job per VM)
Get-ScheduledTask -TaskName 'rw-*' -ErrorAction SilentlyContinue | Where-Object { $_.TaskName -ne (` + psq(j.Task()) + `) } | ForEach-Object { Stop-ScheduledTask -InputObject $_ -ErrorAction SilentlyContinue; Unregister-ScheduledTask -InputObject $_ -Confirm:$false -ErrorAction SilentlyContinue }
foreach ($p in @(Get-Process -Name 'Runner.Listener','Runner.Worker' -ErrorAction SilentlyContinue)) { & taskkill.exe /T /F /PID $p.Id 2>&1 | Out-Null }
if (Test-Path $root) { Get-ChildItem $root -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -ne $name -and (Test-Path (Join-Path $_.FullName '.rw-job')) } | ForEach-Object { Remove-Item $_.FullName -Recurse -Force -ErrorAction SilentlyContinue } }
`
	if shared {
		sweep = `# sweep this slot's leftover runner (other jobs share the machine)
foreach ($p in @(Get-CimInstance Win32_Process -Filter "Name='Runner.Listener.exe' OR Name='Runner.Worker.exe'" | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($rd.TrimEnd('\') + '\',[StringComparison]::OrdinalIgnoreCase) })) { & taskkill.exe /T /F /PID $p.ProcessId 2>&1 | Out-Null }
`
	}
	return psPrelude + `$name=` + psq(j.Runner) + `; $dir=` + psq(j.Dir()) + `; $root=` + psq(j.WorkRoot) + `; $rd=` + psq(j.RunnerDir) + `
` + sweep + `foreach ($f in '.runner','.credentials','.credentials_rsaparams') { Remove-Item (Join-Path $rd $f) -Force -ErrorAction SilentlyContinue }
New-Item -ItemType Directory -Force -Path ` + psq(j.WorkFolder()) + ` | Out-Null
New-Item -ItemType Directory -Force -Path ` + psq(j.Temp()) + ` | Out-Null
New-Item -ItemType Directory -Force -Path ` + psq(j.ToolCache()) + ` | Out-Null
New-Item -ItemType File -Force -Path (Join-Path $dir '.rw-job') | Out-Null
` + j.cargoHomeSnippet() + `$cfg=[Console]::In.ReadToEnd().Trim()
if (-not $cfg) { throw 'empty jit config' }
$cf=` + psq(j.Cfg()) + `
[IO.File]::WriteAllText($cf, $cfg)
& icacls.exe $cf /inheritance:r /grant:r ("$($env:USERNAME):(F)") 'SYSTEM:(F)' | Out-Null
$cmd=@'
` + j.taskCmd() + `
'@
` + cpuLimitSnippet(j.Cmd(), cpus) + `[IO.File]::WriteAllText(` + psq(j.Cmd()) + `, ([string]::Join([Environment]::NewLine, ($pre + ($cmd -split "\r?\n"))) + [Environment]::NewLine))
$a=New-ScheduledTaskAction -Execute 'cmd.exe' -Argument $arg
$p=New-ScheduledTaskPrincipal -UserId ([System.Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType ` + logon + ` -RunLevel Highest
$s=New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero)
Register-ScheduledTask -TaskName ` + psq(j.Task()) + ` -Action $a -Principal $p -Settings $s -Force | Out-Null
Start-ScheduledTask -TaskName ` + psq(j.Task()) + `
'started'
`
}

// stopScript ends the runner's task and process trees.
func stopScript(j jobPaths, graceSecs int) string {
	return "$ErrorActionPreference='Continue'\n" + j.killSnippet(graceSecs) + "'stopped'\n"
}

// cleanupScript is idempotent: it removes everything the runner left.
// wipeTemp also empties the user's TEMP: only on a dedicated VM, never on a
// host someone uses (jobs there have their own TEMP in the job dir).
func cleanupScript(j jobPaths, wipeTemp bool) string {
	temp := ""
	if wipeTemp {
		temp = "Get-ChildItem $env:TEMP -Force -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force -ErrorAction SilentlyContinue\n"
	}
	gone := psq(j.Dir())
	if j.OwnCargo {
		gone += "," + psq(j.CargoHome())
	}
	return "$ErrorActionPreference='Continue'\n" + j.killSnippet(0) + `Unregister-ScheduledTask -TaskName $tn -Confirm:$false -ErrorAction SilentlyContinue
$left=0
foreach ($d in ` + gone + `) {
  for ($i=0; $i -lt 5 -and (Test-Path $d); $i++) { Remove-Item $d -Recurse -Force -ErrorAction SilentlyContinue; if (Test-Path $d) { & cmd.exe /d /c ('rd /s /q "' + $d + '"') 2>&1 | Out-Null }; if (Test-Path $d) { Start-Sleep 2 } }
  if (Test-Path $d) { $left=1 }
}
` + temp + `$cut=(Get-Date).AddDays(-7)
Get-ChildItem (Join-Path $rd '_diag') -File -ErrorAction SilentlyContinue | Where-Object { $_.LastWriteTime -lt $cut } | Remove-Item -Force -ErrorAction SilentlyContinue
"leftover=$left"
`
}

// statsScript prints "state=<task state> procs=<n> log=<bytes> diag=<bytes>".
func statsScript(j jobPaths) string {
	return `$ErrorActionPreference='SilentlyContinue'
$t=Get-ScheduledTask -TaskName ` + psq(j.Task()) + `
$state='Missing'; if ($t) { $state=[string]$t.State }
$rd=` + psq(j.RunnerDir) + `
$procs=@(Get-CimInstance Win32_Process -Filter "Name='Runner.Listener.exe' OR Name='Runner.Worker.exe'" | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($rd.TrimEnd('\') + '\',[StringComparison]::OrdinalIgnoreCase) }).Count
$log=0; $i=Get-Item ` + psq(j.Log()) + `; if ($i) { $log=$i.Length }
$diag=0; $m=Get-ChildItem ` + psq(j.Diag()) + ` -File | Measure-Object Length -Sum; if ($m.Sum) { $diag=$m.Sum }
$cpu=[long]((Get-Process | Measure-Object CPU -Sum).Sum)
$os=Get-CimInstance Win32_OperatingSystem; $mem=0; if ($os) { $mem=[long](($os.TotalVisibleMemorySize-$os.FreePhysicalMemory)*1024) }
"state=$state procs=$procs log=$log diag=$diag cpu=$cpu mem=$mem"
`
}

// guestStats is the parsed output of statsScript.
type guestStats struct {
	State string
	Procs int
	Log   int64
	Diag  int64
	CPU   float64 // seconds, all live processes
	Mem   int64   // bytes in use, whole machine
}

func (g guestStats) Alive() bool { return g.State == "Running" || g.Procs > 0 }

func parseGuestStats(out string) (guestStats, error) {
	var g guestStats
	seen := false
	for _, f := range strings.Fields(out) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "state":
			g.State, seen = v, true
		case "procs":
			if n > 0 && n <= math.MaxInt32 {
				g.Procs = int(n)
			}
		case "log":
			g.Log = n
		case "diag":
			g.Diag = n
		case "cpu":
			g.CPU = float64(n)
		case "mem":
			g.Mem = n
		}
	}
	if !seen {
		return g, fmt.Errorf("unparseable guest stats")
	}
	return g, nil
}

// installKeyScript adds a public key to administrators_authorized_keys with
// the ACL sshd requires, and makes PowerShell the default ssh shell.
func installKeyScript(pub string) string {
	return psPrelude + `$f='C:\ProgramData\ssh\administrators_authorized_keys'
$k=` + psq(strings.TrimSpace(pub)) + `
New-Item -ItemType Directory -Force -Path (Split-Path $f) | Out-Null
$have=@(); if (Test-Path $f) { $have=@(Get-Content $f) }
if ($have -notcontains $k) { Add-Content -Path $f -Value $k -Encoding ascii }
& icacls.exe $f /inheritance:r /grant 'Administrators:F' /grant 'SYSTEM:F' | Out-Null
New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell -Value 'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' -PropertyType String -Force | Out-Null
'key=installed'
`
}

// disableRunnerServicesScript stops and disables actions.runner.* services
// without deleting their files, and prints their names (one per line).
const disableRunnerServicesScript = `$ErrorActionPreference='Continue'
foreach ($s in @(Get-Service -Name 'actions.runner.*' -ErrorAction SilentlyContinue)) {
  Stop-Service -InputObject $s -Force -ErrorAction SilentlyContinue
  Set-Service -Name $s.Name -StartupType Disabled
  "service=$($s.Name)"
}
`
