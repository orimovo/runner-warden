# Configuration

`/etc/runner-warden/<instance>/config.toml`. `setup` writes it; edit and `systemctl restart runner-warden@<instance>`. Check with `runner-warden config validate`. To keep it in a GitHub repo instead and have the service apply each new version itself, see [Config from GitHub](#config-from-github).

```toml
prefix = "my-ci"                 # required, no default

[limits]
memory_budget = "22GiB"          # hard cap for all jobs (slice MemoryMax)
swap_max = "2GiB"
reserved_cores = "0-1"           # never pinned to jobs
default_job_mem = "2GiB"         # cost of jobs no rule matches, until they have run 3 times (then learned)
cpu_budget = 0                   # logical CPUs jobs share; 0 = all outside reserved_cores, -1 = unchecked
cpu_overcommit = 1.0             # jobs may reserve up to this many times cpu_budget (1-4); memory is never overcommitted
default_job_cpus = 2             # CPU cost of jobs whose rule sets none, until they have run 3 times (then learned)
light_threshold = "1GiB"         # jobs at or below may overtake held jobs, if they leave its CPU free
lanes = 4                        # scale sets per repo/org and OS
admission_timeout = "40m"
external_reserved = "0B"         # memory used by things outside runner-warden

[linux]
enabled = true
image = "ghcr.io/actions/actions-runner:latest"  # what Linux jobs run in: this, or base, or dockerfile (see "The runner image")
# base = "ubuntu:24.04"          # a Debian or Ubuntu image; runner-warden adds the Actions runner
# dockerfile = "/etc/runner-warden/my-ci/Dockerfile"  # a Dockerfile of yours; runner-warden builds it
# runner_version = "2.330.0"     # with base: pin the Actions runner (default: latest when built)
runner_uid = 1001
tmpfs_size = "8GiB"              # /tmp in runner containers
persistent_names = ["my-device-*"]  # containers jobs create with a matching name outlive the runner
allowed_images = ["ghcr.io/my-org/*"]  # images repos may pick in .github/runner-warden.yml; empty = off

[[linux.build]]                  # a runner image runner-warden builds: the default image + apt packages
name = "desktop"
packages = ["clang", "cmake", "ninja-build", "pkg-config", "libgtk-3-dev"]

[auto_cache]                     # warm tool and package caches for Linux jobs, no setup needed
scope = "repo"                   # repo (default) | org (repos of an owner share: warmer, must trust each other) | off
max_size = "50GiB"               # least recently used caches are removed past this

[[cache]]                        # shared host dirs, mounted into runners and job containers
name = "pub"
host_path = "/opt/ci-cache/flutter-pub"
env = "PUB_CACHE"                # exported pointing at container_path
uid = 1001
dir_mode = "2775"

[[cost]]                         # owner/repo/workflow-file/job, path.Match per segment
match = "my-org/app/ci.yml/maestro*"
mem = "15GiB"
pinned_cores = 3                 # optional: whole physical cores, SMT siblings together
cpus = 4                         # optional: shared logical CPUs (ignored with pinned_cores)
devices = ["/dev/kvm"]           # optional: host devices for matching jobs
image = "ghcr.io/my-org/android-ci:1"  # optional: runner image for matching jobs (beats the repo file), or a [[linux.build]] name
local = true                     # optional: never on a [[linux.host]] (devices/pinned cores imply it)
machine = "pc-wsl"               # optional: only on this machine (any host or vm name, or "local"), waiting while it is busy
max_concurrent = 2               # optional: at most this many matching jobs run at once (0 = no cap), so a pinned rule leaves the machine's other slots free

[hang]
idle = "30m"                     # no CPU, IO or job output
max_duration = "6h"
rerun_on_runner_loss = true
# Also, always on: a runner still working on a run GitHub has finished
# (usually cancelled) is killed 3 minutes later, and a job held over 15
# minutes logs "queue stalled" with the job the queue waits behind.

[stale]
cancel_closed_prs = true
cancel_deleted_branches = true

[image_gc]                       # unused images and build cache; never an image a container uses, never during a pull
high_watermark_percent = 85      # run when the Docker disk is this full...
interval = "20h"                 # ...and at least this often (kept across restarts)
unused_for = "24h"               # only images and build cache untouched this long

[volume_gc]                      # volumes no container uses, in the same pass; see "Disk reclaim"
enabled = false                  # opt-in: also removes volumes runner-warden did not create
min_age = "24h"                  # only volumes older than this
keep = ["my-cache-*"]            # path.Match globs on volume names never removed; default none
dry_run = false                  # true: log what would be removed, remove nothing

[[target]]
org = "my-org"                   # org-level runners (needs admin:org)
runner_group = "Default"
os = ["linux", "windows"]

[[target]]
repo = "me/tool"                 # repo-level runners
weight = 2                       # share under contention
max = 0                          # 0 = unlimited

[windows]
enabled = true
max_concurrent = 1               # number of Windows licences
idle_ttl = "15m"                 # stop idle VMs
keep_work = false                # true: checkouts outlive jobs (see below)

[[windows.vm]]
name = "build"
mem = "8GiB"
cpus = 8
disk_size = "96G"
ssh_port = 2222                  # bound to 127.0.0.1 only
targets = ["my-org", "me/tool", "!my-org/big"]  # owners or owner/repo; "!" excludes one; ["*"] = any

[[linux.host]]                   # another Linux machine (or WSL distro) for overflow jobs
name = "pc-wsl"
address = "pc.example.ts.net"    # host or host:port (default 22)
ssh_user = "me"                  # default root; key: linux.ssh_key_file (default windows.ssh_key_file)
exec = "wsl -d Ubuntu -u root --"  # runs commands as root there; default "sudo -n"
# Leave all three out and the host sizes itself: one job per CPU, its RAM less 15% (at least 2 GiB).
keep_free = "6GiB"               # or: RAM kept for the machine's own use; jobs get the rest it reports
# memory_budget = "28GiB"        # or: memory its jobs may use (cut to the RAM less what it keeps free)
# max_concurrent = 4             # optional job cap on top; one per CPU when sized from keep_free or nothing
targets = ["my-org"]

[macos]                          # macOS jobs, in tart VMs on separate Macs
enabled = true
# Run in each guest as its user (zsh login shell, -e) until it has run this
# exact script: on a new VM and after each edit. Keep it safe to run again.
setup = '''
brew list rustup >/dev/null 2>&1 || brew install rustup
grep -q opt/rustup/bin ~/.zprofile || echo 'export PATH="/opt/homebrew/opt/rustup/bin:$PATH"' >> ~/.zprofile
'''

[[macos.host]]
name = "mac"
address = "mac.example.ts.net"
ssh_user = "me"                  # owns the tart VM; key: macos.ssh_key_file (default windows.ssh_key_file)
vm = "runner-xcode"              # a running tart VM with the guest agent
targets = ["my-org"]             # add "macos" to the target's os list too
max_concurrent = 2               # jobs at once in the VM (default 1); size the VM for them (`tart set`)
# The VM persists between jobs. When its disk has under 20 GiB free, a job
# start with no other job running first clears Xcode DerivedData/Archives, simulator caches and the
# Homebrew, SwiftPM and CocoaPods caches.
tool_cache_max = "10GiB"         # budget for the shared tool cache (_tool); default: none
tool_cache_target = "8GiB"       # trimmed down to this; default 80% of the max
tool_cache_pinned = ["xcodes"]  # tools or tool/version patterns never removed; repos pin their own with keep_tools
min_guest_free = "10GiB"         # free space the guest needs to take a job (default)
min_host_free = "20GiB"          # free space the Mac's tart storage needs (default)

[[windows.package]]              # kept installed on every Windows VM and host (winget)
id = "Microsoft.VisualStudio.2022.BuildTools"
override = "--quiet --wait --norestart --add Microsoft.VisualStudio.Workload.VCTools --includeRecommended"

[[windows.package]]              # without winget: download, check the digest, run the installer
id = "rustup"                    # a name, for logs
url = "https://static.rust-lang.org/rustup/archive/1.29.4/x86_64-pc-windows-msvc/rustup-init.exe"
sha256 = "0dc87b5146cae6cc2f7dd73ba0c44d5937cdbb50b3937d6a5bb3b9a8f303876b"
args = "-y --default-toolchain none --profile minimal"
check = "%USERPROFILE%\\.cargo\\bin\\rustup.exe"   # exists once installed; %VARS% are the SSH user's

[[windows.host]]                 # a separate Windows machine, driven over SSH
name = "pc"
address = "pc.example.ts.net"    # host or host:port (default 22)
ssh_user = "me"                  # an administrator; default windows.ssh_user
task_logon = "S4U"               # default S4U: runs whether or not anyone is signed in
max_concurrent = 2               # jobs at once (default 1), each with its own runner install, TEMP and CARGO_HOME
cpus = 8                         # logical CPUs its jobs may use, all together (default: every CPU)
targets = ["my-org"]

[[shared_machine]]               # one PC behind several host entries (here a Windows host + its WSL distro)
name = "pc"
max_concurrent = 4               # jobs at once across its hosts; at least one per host
hosts = ["pc", "pc-wsl"]         # [[windows.host]] and [[linux.host]] names
```

### Keeping the work folder (`keep_work`)

By default each Windows job checks out into a new folder (`<work_dir>\<runner>\_work`) that is deleted with the job, so every build starts from nothing. `keep_work = true` gives the runner one folder that stays: `<work_dir>\_work` (a host that runs several jobs at once has one per job slot: `_work-s2`, `_work-s3`, …).

| Aspect | Behaviour |
|---|---|
| What stays | Each repo's checkout and whatever the job left in it, at the same path every run (`<work_dir>\_work\<repo>\<repo>`) |
| To use it | The workflow must ask: `actions/checkout` with `clean: false`. The default checkout still runs `git clean` and starts fresh |
| What still goes | The job's own dir (JIT config, log, TEMP) and stray processes started from the work folder |
| Trust | A job can read and change what an earlier job left, across every target the machine serves. Keep it off where targets do not trust each other |
| Where | VMs and hosts. Jobs that run side by side on a host never share a folder; a repo may be checked out once per slot, so a job can land in a slot whose build is older |
| Disk | Nothing trims the folder: checkouts of repos no longer built stay until removed by hand |

## Windows hosts

A `[[windows.host]]` runs Windows jobs on another machine, like a VM that is always on: one at a time, or `max_concurrent` at once.

| Aspect | Behaviour |
|---|---|
| Setup | `runner-warden windows host-script <host>` prints PowerShell to run once, elevated, on the machine (OpenSSH Server + runner-warden's key). The service then installs the baseline and runner files by itself once the host answers, and again after a release changes the baseline ([self-setup](#self-setup-and-repair)). A host takes no job until its first setup succeeds. `runner-warden windows host-setup <host> [--script tools.ps1]` still runs it by hand, e.g. with an extra script |
| Routing | Running local VMs with room first, then the host with the most free slots (config order on a tie). A host that does not answer over SSH is skipped and re-checked every minute; a job whose start finds it unreachable is retried on another machine |
| Budget | Uses none of this host's memory or CPU and no `max_concurrent` licence |
| Per job | Ephemeral JIT runner, work dir and its own TEMP wiped, tool cache kept at `<work_dir>\_tool`. With `max_concurrent` > 1 each slot has its own runner install (`<runner_dir>-s<n>`); jobs never sweep each other, and the signed-in user's TEMP is never touched |
| Rust | With `max_concurrent` > 1 each job has its own `CARGO_HOME`, `<work_dir>\_cargo` (`_cargo-s2`, … for the other slots), made when it starts and removed with it, so a job that cleans it (`rust-cache` does) cannot break another. It holds copies of the programs in the SSH user's `.cargo\bin` and of its settings and credentials, and its `bin` leads `PATH`. Crate downloads are not copied: each job fetches what it needs or restores it with `rust-cache`, whose key includes the path, so each slot has its own cache. Toolchains (`RUSTUP_HOME`) stay shared. Programs a job adds with `cargo install` go with the job: install lasting ones as the SSH user |
| CPU limit | `cpus = 8` keeps the host's jobs, all of them together, on 8 logical CPUs: the efficiency cores first, where the CPU has them, then the last ones, so a PC someone uses stays cooler and responsive. Jobs also get `CARGO_BUILD_JOBS` and `NEXTEST_TEST_THREADS` set to it, so Rust builds do not start more work than fits; a workflow can override those, not the CPUs. No effect when the machine has no more CPUs than that. Applies to jobs started after the change. A WSL host on the same PC is not covered: set `processors` in its `.wslconfig` |
| Limits | The machine must stay on and reachable; runner-warden cannot restart it. Hang detection reads whole-machine CPU and the runner logs |

## Linking machines

`sudo runner-warden host add` writes the `[[linux.host]]`, `[[windows.host]]` or `[[macos.host]]` entry for you (keeping a backup and your comments), enables the section and adds the OS to the targets it serves.

| Kind | You do on the machine | The wizard checks / fixes |
|---|---|---|
| `linux` | Add the shown key to `~/.ssh/authorized_keys` (root, or a user with passwordless sudo) | root, systemd, Docker Engine (installs `docker.io` on apt distros) |
| `wsl` | Run the shown PowerShell once, elevated (OpenSSH Server + key) | picks the distro; root, systemd, Docker Engine (installs it), a keep-alive startup task (adds it) |
| `windows` | Run the shown PowerShell once, elevated | installs the baseline and runner files over SSH |
| `macos` | Turn on Remote Login, add the shown key | picks a running tart VM; guest agent, Xcode, guest uid |

Every question has a flag (`--kind --address --user --name --targets --distro --vm --memory-budget --jobs`); `--yes` takes defaults and accepts fixes, `--no-restart` leaves the restart to you. `runner-warden host list` shows linked machines.

## Self-setup and repair

runner-warden sets linked machines up and mends what is known to break by itself, so nobody signs in to fix a host. Each step's state is in `runner-warden status` (a `SETUP` table of steps not done, with the error and the next retry) and in the status sent to the cloud (`repairs`). A failed step is retried after 1 minute, doubling to 1 hour; a machine that does not answer leaves its step pending. Every step that installs something or starts a VM is an operation a restart in place waits for, and none starts while a restart is waiting.

| Machine | Step | When | What it does |
|---|---|---|---|
| `[[windows.host]]` | `host-setup` | New, or set up with an older baseline (recorded in `<state_dir>/windows/<host>/setup.key`) | `windows host-setup`: the baseline and runner files |
| Windows VM or host | `packages` | `[[windows.package]]` edited, every 30 minutes while idle, or a job found no `rustup` | Installs what is missing |
| `[[linux.host]]` | `host-setup` | Its Docker backend cannot be prepared | `host add`'s checks with fixes: installs Docker Engine (apt distros). Root through `exec` and systemd are reported, not changed |
| WSL `[[linux.host]]` | `wsl-keepalive` | Once per service start | Adds the startup task that keeps the distro running if it is missing |
| `[[macos.host]]` | `vm` | The guest does not answer but the Mac does, and the VM is stopped | Starts it under a launchd agent (`com.orimovo.runner-warden.tart.<vm>`, `KeepAlive`). A running VM whose guest stays silent for 5 minutes, or a missing VM, is a failure |
| `[[macos.host]]` | `setup` | `[macos] setup` has not run in full in the guest | Runs it |

## Linux hosts

A `[[linux.host]]` takes Linux jobs this host cannot fit. It runs the same Docker backend, driven over SSH; the daemon keeps the scale sets and the scheduler.

| Aspect | Behaviour |
|---|---|
| Needs | SSH to the machine, Docker Engine and systemd there, root through `exec`. runner-warden installs its own binary at `binary` (default `/usr/local/bin/runner-warden`) and replaces it after every update |
| Routing | This host first. A job goes to a host only when this host's memory or CPU budget (or `max_runners`) cannot fit it, a reachable host serving its target has room for it, and its rule is not `local`. Hosts are tried in config order |
| Budget | Host jobs reserve none of this host's memory or CPU. With `memory_budget` a host takes jobs until their memory costs fill it, the same cost a job reserves here: its `[[cost]]` `mem`, else the p90 of its learned peaks plus 15%, else `default_job_mem`, plus `runner_overhead`. Two 7 GiB jobs never land together on a 12 GiB budget, while several small ones fill the gaps. `max_concurrent` caps the job count on top (no cap with a `memory_budget`) |
| Sizing | The host's agent reports its RAM and CPUs on each probe. With no `max_concurrent`, `memory_budget` or `keep_free` it takes one job per CPU and its RAM less 15% (at least 2 GiB); `keep_free` sets that reserve instead. A `memory_budget` larger than the RAM less the reserve is cut to it and logged (`remote host sized down`). Until the host reports (an older agent), an unsized host takes 2 jobs. Status shows the budget in force |
| Fairness | Once a job that could go to a host has waited past `reserve_after` without room there, only light jobs (`light_threshold`) may take that host before it, so small jobs cannot keep a heavy one off for good. A job bigger than the whole budget runs there alone |
| Limits | The budget is planned memory, not a cgroup cap. GitHub gives a lane's job to any idle runner of its scale set and host runners have no job hook to hold one back, so a runner can take a heavier job than it was started for; the host then counts the heavier job, logs `remote host over its memory budget` when that overshoots, and takes no more until it fits again. Leave some RAM (and swap) outside the budget for that. `runner-warden status` shows each host's reserved memory of its budget |
| Per job | Ephemeral JIT runner with its Docker proxy, caches (`[[cache]]` paths, created there) and per-job image (falls back to the default when the host cannot pull it). No job hooks, no persistent containers |
| Outages | Probed every minute. A host that stops answering takes no new jobs; its runners stay tracked for 15 minutes, then count as gone |
| WSL | Behind Windows OpenSSH use `exec = "wsl -d <distro> -u root --"`. Install Docker Engine inside the distro (`apt install docker.io`, systemd on in `/etc/wsl.conf`), not Docker Desktop. WSL stops a distro with no session attached: keep one, e.g. a startup task running `wsl.exe -d <distro> -u root -- sleep infinity` |

## Shared machines

A `[[shared_machine]]` divides one PC between the host entries it carries, typically a `[[windows.host]]` and the same PC's WSL `[[linux.host]]`. Without it, each entry is budgeted alone and together they can overload the PC.

| Aspect | Behaviour |
|---|---|
| Cap | Its `hosts` run at most `max_concurrent` jobs together. Each host's own `max_concurrent` and `memory_budget` still apply |
| Waiting | A host's waiting jobs: held jobs of its OS and targets, not `local` or pinned elsewhere. Linux jobs this host has room for now do not count |
| Next slot | Goes to the host with the most waiting jobs. A tie goes to the Windows host. A host only yields to one that can start a job now, so no slot sits idle |
| No starvation | A host with waiting jobs and no runner on the PC always keeps one slot. With one OS waiting, it may use the whole PC |
| Status | `runner-warden status` prints a `shared` line per machine: slots used, then each host's runners and waiting jobs |
| Limits | Counts runners, not memory: Windows jobs on a host have no memory cost. Already-running jobs are never stopped to rebalance. A Windows job whose next machine is the shared host waits for its share there, even if a stopped local VM could boot for it |

## macOS hosts

A `[[macos.host]]` runs macOS jobs in a tart VM on another Mac: one at a time, or `max_concurrent` at once. Workflows use `runs-on: <prefix>-macos`.

| Aspect | Behaviour |
|---|---|
| Needs | Remote Login on the Mac with runner-warden's public key, tart, and a VM that stays running (e.g. a launchd agent running `tart run <vm> --no-graphics` with `KeepAlive`). The VM needs the tart guest agent (all Cirrus Labs images have it) |
| Per job | A fresh JIT runner, cloned from a template install in the guest (`~/rw/<instance>/template`, kept at `runner_version`), started as a launchd job in the guest user's GUI session so the login keychain works. Its dir, with the work dir, is `~/rw/<instance>/slots/<n>`: emptied for each job and removed afterwards, along with processes still naming it, but at the same path every time, since build caches (`actions/cache`, `rust-cache`) only match on the same paths. A job takes the lowest free slot, so with several at once each slot has its own cache entries; the tool cache (`RUNNER_TOOL_CACHE`, `~/rw/<instance>/_tool`) and caches elsewhere in the guest stay |
| Several at once | With `max_concurrent` > 1 the jobs share one VM, so give it the CPUs and memory for all of them, and set `min_guest_free` with room for their builds. Each has its own runner and work dir, and its own `CARGO_HOME` (a copy of the guest user's, removed with the job); they share the guest user's home, login keychain, temp folder and simulators, so keep 1 if jobs change those (a default keychain, one simulator). Jobs start one after another, so toolchains and packages are never installed twice at once. An edited `[macos] setup` can run beside running jobs, so let it only add tools. Shared caches are only cleared while no job runs, and CPU and memory are counted per job |
| Clock | The guest clock is synced when it drifts over 30s (a sleeping Mac leaves it behind, and the runner's token then looks expired) |
| Budget | Uses none of this host's memory or CPU. Waiting macOS jobs never hold back jobs here |
| Outages | Probed every minute; a sleeping or unreachable Mac takes no jobs. A stopped VM is started ([self-setup](#self-setup-and-repair)) |
| Tool cache | With `tool_cache_max` set, after each job (once the VM is idle) runner-warden measures `_tool` per tool version (`_tool/<tool>/<version>`). Over the budget, it removes the least recently used versions until the cache is at `tool_cache_target`, never one matching `tool_cache_pinned` or a repo's [`keep_tools`](#keeping-tools-on-a-mac). A version's last use is recorded outside the cache, from processes running out of it (sampled every 15s during a job) and from paths in the job's runner logs; a version never seen in use counts from when it was installed. The cache is measured again at most every 30 minutes while idle |
| Free space | Before each job, the guest's data volume and the Mac's tart storage (`$TART_HOME`, default `~/.tart`) are checked against `min_guest_free` and `min_host_free`. If either is short, the guest's rebuildable caches are cleared and the tool cache trimmed to its target, then both are checked again. If space is still short the host is paused: it takes no jobs, `status` shows it `PAUSED (disk)` and names the filesystem, and it resumes once a check (every minute while paused) finds room. Guest and host free space are reported separately, since freeing space in the guest does not always give it back to the Mac |
| Abandoned runners | Every 5 minutes, a runner dir with no runner-warden job, no running launchd job or process and older than 10 minutes (left by a failed cleanup or a restart) is removed |
| Slot | Cleanup and trimming hold the Mac's slot: a job never starts while they run |
| Watching | `runner-warden status` shows each Mac's guest and host free space, its tool cache against the budget, the guest caches' size (measured with `du` at each check), its tart VMs and the unused ones (delete those with `runner-warden cleanup` or on the cloud's Storage page, after typing the name). `runner-warden logs -f --grep 'mac '` follows each pre-job disk check, trims, cache clears, pauses and abandoned dirs as they happen |
| On request | `runner-warden cleanup [host]` lists what can go on every host (this one, linked Linux hosts, Macs, Windows) and lets you pick; on a Mac it is the cleanup below, run now. `runner-warden mac cleanup [host]`, kept for scripts, runs the Mac part: holds the slot, removes abandoned runner dirs, clears the guest's rebuildable caches, trims the tool cache to `tool_cache_target` (pinned tools stay) and prints guest and host free space before and after. `--dry-run` only shows what it would remove; `--wait 30m` waits for a running job instead of refusing |
| Other VMs | Stopped tart VMs other than `vm`, and cached images, are listed in `status` with their allocated size (clones can share some of it). runner-warden never deletes one on its own, since it can't tell whether a VM is still a template. `runner-warden cleanup` lists each one unticked; tick it and type its name to delete it (without a terminal: `--delete <name>`). It is checked again just before: only a VM still stopped and unused here is deleted |

## Login sessions

Shells, agents and tmux run outside the job slice, so `memory_budget` does not limit them. `[[sessions]]` does, per user, on the daemon's own Linux host:

```toml
[[sessions]]
user = "ci-operator"             # not root or a system account
memory_max = "8GiB"              # RAM for everything this user runs (user-<uid>.slice)
swap_max = "8GiB"
protect = ["tmux: server", "/home/ci-operator/.local/share/agent/versions/*"]
protect_score = -600             # OOM score of the protected processes (-999 to -1)

[[sessions]]
user = "worker"
restricted = true                # setup creates it: no sudo, no privileged groups
authorized_keys = ["ssh-ed25519 AAAA... me@laptop"]
memory_max = "16GiB"
swap_max = "16GiB"
```

To give a total instead, and have it divided:

```toml
[session_total]                  # everything the listed users have between them
memory_max = "8GiB"              # two users with no memory_max of their own get 4GiB each
swap_max = "16GiB"
```

A user with its own `memory_max` or `swap_max` keeps it, and the others divide what is left. Shares are fixed: an idle user's share is not lent to another, and adding a user shrinks the others at the next start.

| Key | Effect |
|---|---|
| `memory_max`, `swap_max` | Past them the kernel kills inside this user's slice only. Unset = unlimited. |
| `protect` | Globs on a process name or executable path (`*` does not cross `/`). Matches get `protect_score`; every 5s, any other process of the user that has that score, because it inherited it, is reset to 0. |
| `restricted` | `sudo runner-warden setup` creates the account, and fails if it has sudo rules or is in `sudo`, `docker`, `lxd`, `disk`, the control group or a similar group. |
| `authorized_keys` | SSH public keys `setup` writes for a restricted user, between marker lines; other lines are kept. Log in with `ssh worker@host` through the host's own SSH server. |

- Only `setup` creates accounts and installs keys, never the running service: after a change, run it again.
- A cap on a user with `sudo` or `docker` stops accidents, not that user: either one can lift it.
- Leave room for jobs: the `memory_max` values plus `limits.memory_budget` should fit the host's RAM.
- If another script sets the same score, list the same processes in `protect` or remove the script, or they undo each other.
- Removing an entry lifts its limits at the next start. The account and its keys stay: delete them yourself.
- If the SSH server limits who may log in (`AllowUsers`, `AllowGroups`), add the user there.
- Older versions reject a config with this section: upgrade every host that reads it first.

## Sizing jobs

| Situation | Do |
|---|---|
| A job needs lots of memory (emulators, big builds) | Add a `[[cost]]` rule. Until it fits, the job waits in GitHub's queue, its timeout not ticking |
| CPU-heavy jobs (Gradle, compilers, VMs) | `cpus = N` on their rule. A job starts only when its memory and CPU both fit; pinned cores' threads count against `cpu_budget` |
| Timing-sensitive tests | `pinned_cores = N` on their rule |
| A job must run on one machine (a device attached to it, its toolchain, testing it) | `machine = "<name>"` on its rule. It waits for that machine instead of running elsewhere; `"local"` means this host |
| Small, fast jobs | Leave them at or below `light_threshold` so they overtake held heavy jobs (once a job has waited `reserve_after`, they overtake it only while the CPU it needs stays free) |
| Jobs held for CPU while the host is mostly idle | Raise `cpu_overcommit` (e.g. 1.5): CPU reservations are worst cases and jobs rarely peak together. A busy host slows down instead of refusing jobs; memory stays strict |

A job with no rule setting `mem` learns its cost: after 3 runs (cancelled runs aren't counted) it reserves the p90 of its last 20 peaks plus 15%, at least 256 MiB, instead of `default_job_mem`. A job that only waits drops to the floor; one that peaks far above the default stops being under-reserved. A rule's `mem` always wins, so drop a hand-set rule to let a job learn. `runner-warden logs` shows each job's `peak_mem` and `cost` when it finishes.

CPU is learned the same way for jobs on this host whose rule sets no `cpus`: the monitor samples each runner's CPU every 15 seconds, and after 3 runs a job reserves the p90 of its average CPU over recent runs plus 15%, at least 0.25 CPU and at most `cpu_budget`, instead of `default_job_cpus`. A guards job that mostly waits stops holding 2 CPUs, so the default `cpu_budget` (every CPU outside `reserved_cores`) fits as many jobs as the host can really run, and `cpu_overcommit` is rarely needed. Jobs on other machines reserve nothing here and learn nothing. CPU is compressible, so a job reserves what it uses on average, not its bursts: a burst only slows its neighbours. The finish log shows `peak_cpu` and `avg_cpu` in millicpus.

The slice's `MemoryMax` is the backstop: a job that exceeds its estimate is OOM-killed (reported in `status` and logs) instead of the host freezing.

## Disk reclaim

One pass reclaims Docker disk on this host, when the Docker disk reaches `image_gc.high_watermark_percent` or every `image_gc.interval`. It is safe while jobs run: nothing a container uses (running or stopped) is ever removed, and no removal is forced.

`runner-warden cleanup` runs the same pass on request and shows what it would remove first. It also runs it on each `[[linux.host]]`, by the same rules (`image_gc.unused_for`, the runner image kept), which the automatic pass does not cover. Volumes are offered only when `volume_gc` is on, and start unticked.

A restart never cuts a requested cleanup short. A config sync or token renewal waits up to 30 minutes for running cleanups (`runner-warden cleanup`, `mac cleanup`, or the cloud Storage page). `update`, `host add` and `setup` also wait before they restart the service. A plain `systemctl stop` or `restart` waits up to 40 seconds, inside the unit's stop timeout. While a restart waits, new cleanups are refused with a message to try again.

| Reclaimed | Only when | Setting |
|---|---|---|
| Images | No container uses them, not `linux.image`, last pulled or tagged over `unused_for` ago. New pulls are held and running ones awaited first; a pass that sees a pull start stops | `[image_gc]`, on |
| Build cache | Untouched for `unused_for`, and the image step was not stopped by a pull | `[image_gc]`, on |
| Volumes | No container uses them, local driver without options, name matches no `keep` glob, older than `min_age` **and** older than every runner now on this host (so nothing a job in flight created) | `[volume_gc]`, off |

⚠️ `volume_gc` removes any matching volume on the host, not only ones jobs made: a volume of a stopped-and-removed compose stack, for example. List in `keep` every named volume that must outlive its containers (shared dependency caches, app data), run once with `dry_run = true` and read `runner-warden logs` (`volume gc would remove volume`), then turn `dry_run` off. Other machines (`[[linux.host]]`) are not covered.

## The runner image

Every Linux job runs in a container of the default runner image. `setup` asks which one to use; name it one of three ways in `[linux]` (set only one).

| Key | You give | runner-warden does |
|---|---|---|
| `image` | An image that already holds the Actions runner. Default: GitHub's own `ghcr.io/actions/actions-runner:latest` (Ubuntu, the runner, git, the docker CLI) | Pulls it at each start |
| `base` | Any Debian or Ubuntu image, e.g. `ubuntu:24.04` or your company's base | Builds an image from it with a `runner` user (uid `runner_uid`, passwordless sudo), git, curl and the Actions runner in `/home/runner` |
| `dockerfile` | The absolute path of a Dockerfile on this host, owned by root and not writable by others (whoever can edit it chooses what every job runs in) | Builds it. An edit is a new image at the next restart |

| Topic | Detail |
|---|---|
| Setup | Asks on the first run. Flags: `--image`, `--base-image`, `--dockerfile`, `--example-dockerfile` (writes the example below to `/etc/runner-warden/<instance>/Dockerfile` and uses it; an existing file is kept) |
| What an image needs | The Actions runner in `/home/runner`, a user with uid `runner_uid` (1001), and `setpriv` (package `util-linux`). `base` and GitHub's image give you all three |
| `base` extras | No docker CLI or other tools unless the base has them: add them with `[[linux.build]]`, or switch to a Dockerfile |
| Freshness | A built image (`base`, `dockerfile`) is rebuilt without the cache at a start once it is over 7 days old, so the base image and the runner inside keep up. GitHub stops serving runners that fall too far behind; `runner_version` pins one, which is then yours to bump |
| Runner download | `base` fetches the runner from GitHub's releases over HTTPS, without a checksum. For a verified, repeatable image use a Dockerfile `FROM ghcr.io/actions/actions-runner:<version>` |
| First start | A built image is built before the service answers: a few minutes the first time, and again at a start after the 7 days. `[[linux.build]]` images on top of it are rebuilt with it |
| Other hosts | Each `[[linux.host]]` pulls or builds the same image itself |

### Private images

Pulls are anonymous unless the instance has a sign-in for the image's registry. ghcr.io needs none: it is pulled with the [GitHub link](#the-github-link), or else the instance's own token (it needs `read:packages`), here and on linked hosts. `[github] registry = "off"` turns that off.

```bash
# GitHub's registry, with a token of its own (wins over the link)
gh auth token | sudo runner-warden registry login ghcr.io -u my-user --password-stdin

# any registry: the password or token comes from stdin, never an argument
sudo runner-warden registry login registry.example.com -u my-user --password-stdin < token.txt
```

| Topic | Detail |
|---|---|
| Commands | `registry login <host>`, `registry logout <host>`, `registry list` (hosts and user names, never passwords) |
| Checked | `login` asks the registry first and stores nothing when refused (`--no-verify` skips that) |
| Stored | `/etc/runner-warden/<instance>/registries.json`, readable by root only. Not in `config.toml`, never logged |
| Used for | Pulling the default image, per-job images and the `FROM` image of anything runner-warden builds. Read at each pull: no restart needed |
| Setup | A private `ghcr.io` image is checked with the GitHub sign-in and needs nothing stored. For another registry, sign in first: `sudo runner-warden --instance <prefix> registry login <host> ...` works before `setup` |
| Other hosts | Stored sign-ins are not sent over SSH: run `registry login` on each `[[linux.host]]` for registries other than ghcr.io (ghcr.io uses the GitHub link there too) |
| Refused pull | The error names the registry and the `registry login` command |

⚠️ A sign-in, the GitHub link and the ghcr.io default included, also applies to the images repos pick in `.github/runner-warden.yml`. Anyone who can open a pull request can then run a job in any private image that both matches `linux.allowed_images` and is readable by the sign-in. Keep `allowed_images` narrow, and prefer a token that can only read packages over the instance's own token.

### An example to start from

A cut-down version of the image runner-warden's own CI uses, with each step explained: [`images/example/Dockerfile`](../images/example/Dockerfile). `setup --example-dockerfile` writes it beside the config for you to edit, and CI builds it on every change so it keeps working.

```dockerfile
# An example runner image to start your own from. It is a cut-down version of
# the image runner-warden's own CI uses (images/runner/Dockerfile).
#
# Use it one of two ways:
#   - let runner-warden build it: copy this file to the host, edit it, and set
#       [linux]
#       dockerfile = "/etc/runner-warden/<instance>/Dockerfile"
#     (`runner-warden setup` offers to do both). An edit is picked up at the
#     next restart: the image is rebuilt because its tag follows the file.
#   - build and push it yourself, then set  image = "ghcr.io/my-org/my-runner:1"
#     and, for a private image, run `runner-warden registry login ghcr.io`.
#
# The one rule for a runner image: GitHub's runner must be in /home/runner,
# owned by a user called "runner". Starting FROM GitHub's image gives you that.
# To start from plain Debian or Ubuntu, set  base = "ubuntu:24.04"  in the
# config and runner-warden adds the runner for you.

# GitHub's own runner image: Ubuntu, the runner, git and the docker CLI.
# Pin a version tag in place of "latest" for builds you can repeat.
FROM ghcr.io/actions/actions-runner:latest

# Installing needs root; the last line hands back to the runner user.
USER root

# Docker sets this to amd64 or arm64, so one file builds for both.
ARG TARGETARCH

RUN set -eux; \
    # 1. Tools from the distribution: add the packages your workflows call.
    apt-get update; \
    apt-get install -y --no-install-recommends \
      build-essential ca-certificates make rsync wget zip zstd; \
    \
    # 2. A tool from its vendor's apt repository (here the GitHub CLI): add
    #    the signing key and the source, then install as usual.
    install -d -m 0755 /etc/apt/keyrings; \
    wget -qO /etc/apt/keyrings/githubcli.gpg https://cli.github.com/packages/githubcli-archive-keyring.gpg; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends gh; \
    \
    # 3. A tool shipped as one binary (here docker compose): download it for
    #    this architecture. Pin a version in the URL for repeatable builds.
    arch="${TARGETARCH:-$(dpkg --print-architecture)}"; \
    case "$arch" in amd64) carch=x86_64 ;; arm64) carch=aarch64 ;; *) echo "unsupported $arch"; exit 1 ;; esac; \
    install -d /usr/local/lib/docker/cli-plugins; \
    wget -qO /usr/local/lib/docker/cli-plugins/docker-compose \
      "https://github.com/docker/compose/releases/latest/download/docker-compose-linux-${carch}"; \
    chmod 0755 /usr/local/lib/docker/cli-plugins/docker-compose; \
    \
    # Keep the image small, and fail the build now if a tool is broken.
    rm -rf /var/lib/apt/lists/*; \
    gh --version; docker compose version

# Jobs run as this user. Leave it last.
USER runner
```

## Build tools

Declare what jobs need; runner-warden installs it, so new machines need nothing by hand. A repo can also ask for tools from this catalogue in its `.github/runner-warden.yml` (`tools:` per OS, names only); entries with `on_demand = true` are installed only where such a repo's jobs run. See [Per-repo tools](repo-tools.md).

| OS | Declare | runner-warden does |
|---|---|---|
| Linux | `[[linux.build]] name + packages`, used by `[[cost]] image = "<name>"` | Builds `FROM` the default runner image with the apt packages on first use, on this host and on each `[[linux.host]]`. The tag hashes the base and packages, so an edit means a fresh build and an unchanged one is never rebuilt |
| Windows | `[[windows.package]] id + override` | Installs, with winget, each package a VM or host doesn't list: on members that are up, after an edit and every 30 minutes while idle (so a package that went missing is reinstalled), and before a job on a member not yet checked. A failure shows in `status` and is retried with backoff. `override` (installer arguments) only applies at first install |
| Windows, no winget | `[[windows.package]] id + url + sha256 + args + check` | When `check` doesn't exist: downloads `url`, refuses it unless its SHA-256 is `sha256`, and runs it (`.msi` through `msiexec /i … /qn`) with `args`. Exit 0 or 3010 with `check` then present is installed. Use it where winget can't start: winget is a Store app, and an SSH or S4U task session often gets "Access is denied". A `failed <id> <reason>` log line names `download`, `sha256-mismatch`, `cannot-start`, `exit-<code>` or `check-missing` |
| macOS | `[macos] setup`, a script | Runs it in each host's guest as the guest user (`zsh -l -e`) when the guest has not run this exact script: a new VM, or after an edit. A hash in `~/rw/<instance>/setup.sha` records the last full run, so a failed run is retried, with backoff (1 minute, doubling to 1 hour), at the next job and between jobs; `status` shows the error. Its output is in `~/rw/<instance>/setup.log`. Jobs get the guest user's login-shell PATH, so what it installs, or puts on PATH in `~/.zprofile`, is found |

## Automatic caches

Every Linux runner gets its scope's cache dir (`/var/cache/runner-warden/<instance>/auto/<scope>`, mounted at the same path so `container:` jobs can use the tool cache too), and the tools are pointed into it, so the second job is warm without any workflow change.

| Variable | Cached |
|---|---|
| `RUNNER_TOOL_CACHE`, `AGENT_TOOLSDIRECTORY` | Versions setup-dotnet/node/java/go/python/dart/terraform download |
| `NUGET_PACKAGES`, `npm_config_cache`, `YARN_CACHE_FOLDER`, `PIP_CACHE_DIR` | Package downloads |
| `GOMODCACHE`, `GOCACHE` | Go modules and build cache |
| `GRADLE_USER_HOME`, `PUB_CACHE`, `TF_PLUGIN_CACHE_DIR` | Gradle, pub and Terraform providers |
| `RUSTUP_HOME` | Rust toolchains (see below) |
| `RW_CACHE_DIR` | The cache root: lets a workflow see it has a warm local cache |

| Aspect | Behaviour |
|---|---|
| Scope | `repo`: per repo. `org`: per owner. A runner uses the scope of the job it was started for; on an org lane GitHub can, rarely, hand it another job of the same org |
| Precedence | A `[[cache]]` that sets the same variable wins; a job's own `env:` wins over both |
| Hot path | Each scope records its last use. Every 30 minutes each machine's caches are measured (`status` shows a CACHES table) and the least recently used scopes not in use are removed until that machine's fit `max_size` |
| Linux hosts | Same dirs (created for the runner user), measured and trimmed through the agent |
| Windows, macOS | Their tool cache and the guest user's home already persist; on a Mac, `tool_cache_max` bounds the tool cache (see macOS hosts) |
| Rust on Windows, macOS | A repo's `rust-toolchain.toml` (or `rust-toolchain`) is installed into the SSH user's (Windows) or guest user's (macOS) rustup home before its runner starts, one install at a time per machine. A machine asked in the last hour is not contacted again. It needs `rustup` there (a `[[windows.package]]`, or `macos.setup`), so the package need not pin a toolchain (`--default-toolchain none`). Without rustup, or on any failure, the job installs it itself. Toolchains runner-warden installed and no job asked for in 14 days are removed (Windows: daily, while the machine runs no job; macOS: with the tool cache scan), with day-old `downloads` and `tmp` files. Toolchains that were already there, and rustup's default, stay |
| Rust | The repo's own `rust-toolchain.toml` (or `rust-toolchain`) is the pin. Before the runner starts, the daemon installs it once per scope with the job's image (`rustup toolchain install`, one at a time, so parallel jobs don't collide); warm jobs find it already there. Toolchains unused for 14 days are removed, and the scope still obeys `max_size`. The image needs `rustup`, e.g. a `[[linux.build]]` with `packages = ["rustup"]`; without it, or on any failure, the job installs the toolchain itself. A `[[cache]]` on `RUSTUP_HOME` turns this off |
| With `actions/cache` | Still downloads on a hit. Skip it when the local cache is there (below) |

Skipping `actions/cache` where runner-warden keeps the cache (a job's own `env:` setting the same variable hides runner-warden's, so read `RW_CACHE_DIR`):

```yaml
- id: rw
  run: echo "dir=${RW_CACHE_DIR:-}" >> "$GITHUB_OUTPUT"
- if: steps.rw.outputs.dir == ''
  uses: actions/cache@v5
  with: { path: ~/.nuget/packages, key: nuget-${{ hashFiles('**/*.csproj') }} }
```

## Finding shared dependencies

`runner-warden deps` reads every workflow (and `.github/runner-warden.yml`) on the default branch of each repo the instance serves and lists what jobs bring onto the runners, grouped across repos. It needs the GitHub token (so `sudo` if only root can read it) and changes nothing.

| Found | From | Suggested when two or more repos use it on this instance's Linux runners |
|---|---|---|
| Images | `container:`, `services:`, `docker://` steps, `docker run`/`pull` in `run:`, the repo file's `image:` | None: image GC keeps an image while jobs use it |
| Volumes | Named volumes in `container`/`services` `volumes:` and `docker run -v` | `[volume_gc] keep` (when volume GC is on) |
| Host folders | Absolute host paths in the same mounts | A `[[cache]]` for the folder |
| Cached paths | `actions/cache` `path:` | `[auto_cache] scope = "org"` for paths the automatic cache keeps, else a `[[cache]]`; with org scope already, skipping `actions/cache` (above) |
| Tools | `setup-node/python/go/java/dotnet`, `setup-ruby`, `flutter-action`, `setup-dart`, `setup-terraform`, `pnpm` versions | `[auto_cache] scope = "org"` |
| apt packages | `apt-get install` / `apt install` in `run:` | One `[[linux.build]]` with them and a `[[cost]]` per repo naming it |

The runner column says where each runs: `linux`, `macos`, `windows` (this instance), `hosted` (GitHub's), `other` (another self-hosted runner) or `expr` (an expression known only at run time). `runs-on: ${{ matrix.os }}` over a literal list counts each entry. Overlap that is only on GitHub-hosted or other runners is listed but gets no suggestion. Values made of expressions (`${{ }}`, `$VAR`) are skipped.

## Per-project runner images

Keep the default image lean; projects that need more ship their own image built `FROM` it (or from any image that meets [what an image needs](#the-runner-image)).

```dockerfile
FROM ghcr.io/actions/actions-runner:latest
USER root
RUN apt-get update && apt-get install -y --no-install-recommends openjdk-17-jdk && rm -rf /var/lib/apt/lists/*
```

The repo picks it in `.github/runner-warden.yml`:

```yaml
image: ghcr.io/my-org/app-ci:1        # every job in this repo
jobs:                                  # first match wins; workflow-file/job-name globs
  - match: ci.yml/android*
    image: ghcr.io/my-org/android-ci:1
```

| Rule | Detail |
|---|---|
| Precedence | `[[cost]] image` → repo file → the default runner image |
| Allowlist | Repo images are used only if they match `linux.allowed_images` (`*` stops at `/`); empty list = repo file ignored |
| Which file | Read from the workflow's ref (a PR can change it), cached 1 min; reusable workflows from another repo read the default branch |
| Pulls | When missing or last pulled over 1h ago, with the registry's sign-in if there is one ([private images](#private-images)), else anonymous. Same ref = one local copy; images sharing a base share its layers. A local copy is used when a pull fails |
| Failure | Missing, invalid or disallowed file, or an image that cannot be pulled → default image, logged |
| Base | The image must keep the runner, `setpriv` and uid 1001 from the base |

⚠️ The image follows the job the runner was started for. If GitHub hands that runner a different job (rare), it runs in the first job's image.

### Keeping tools on a Mac

A repo whose macOS jobs need a tool-cache entry that must not be trimmed (a custom SDK build that setup actions cannot download again) declares it in the same file:

```yaml
keep_tools:                # tool, or tool/version; globs allowed; at most 20
  - flutter/isolink-*
```

| Rule | Detail |
|---|---|
| Names | Matched against the directories under the guest's tool cache, `_tool/<tool>/<version>`, as the installing action created them. `runner-warden status` lists them (TOOL column), as does `runner-warden mac cleanup --dry-run`. A bare tool name keeps every version |
| When | Read at each macOS job's start (from the workflow's ref, cached 1 min) and recorded on that Mac. Removing `keep_tools`, or the file, drops the repo's pins at its next job |
| Lapse | A repo's pins last 30 days after its last job on that Mac, so a retired repo stops holding SDKs |
| Failure | A file that cannot be read or is invalid leaves the repo's earlier pins in place |
| Status | Pinned versions show `kept by <owner/repo>` |

`tool_cache_pinned` on a `[[macos.host]]` still works for tools no repo owns.

## Persistent containers

`linux.persistent_names` opts container names in (`path.Match` globs). A job container created through the proxy with a matching `--name`:

| Aspect | Behaviour |
|---|---|
| Ownership | Labelled `role=persistent`, no runner label: any runner of this instance can list, exec, inspect, `cp`, `logs` and `rm` it. Other instances and non-matching names are unaffected |
| Cleanup | Runner cleanup, reconcile and restore never remove it. `uninstall` does |
| Memory | Runs in the job slice, outside the ledger. Its `memory.current` is added to `external_reserved` every 15s and shown in `status` |

## Config from GitHub

The config can live in a GitHub repo, so it is changed by pull request and the host picks up each merge on its own. `runner-warden setup` asks first on a new host; *Link GitHub* in the menu (`runner-warden config source`) links or unlinks a running one. It is a wizard, with nothing to edit by hand:

| Choice | What happens |
|---|---|
| Link GitHub | Signs you in to GitHub: open github.com/login/device and enter the code shown (builds without runner-warden's own sign-in use the GitHub CLI's instead). Then it lists your repos and the `.toml` files in the one you pick, shows how that file differs from the live config, and asks before applying it. In setup, the image question also offers your ghcr.io images |
| I don't want to use GitHub | config.toml stays on this host, edited by hand as before, and the GitHub sign-in is removed |

### The GitHub link

For device sign-ins, the daemon saves the refresh token on the host and renews the pair ten minutes before expiry. It also checks at startup. If setup copied the same token into the runner token file, the daemon updates that copy and restarts in place to reload it. Separately supplied tokens stay unchanged.

After upgrading from a version that saved only the access token, sign in again once through Cloud or `runner-warden config source` to enable renewal. Repeat this if GitHub revokes or expires the refresh token.

The sign-in is kept on the host in `/etc/runner-warden/<instance>/github-link.json` (root only, never logged or shown) and used for:

| Use | Detail |
|---|---|
| Config | Reading the linked config file. A `token_file` in `config-source.toml` wins over it |
| Images | Pulling from ghcr.io, here and on every `[[linux.host]]` (sent with each request over SSH, on stdin). A `registry login ghcr.io` on a machine wins over it. Without a link, the instance's own token (`github.token_file`) pulls from ghcr.io; `[github] registry = "off"` stops both |
| Setup | On a new host the same sign-in is also the service's token, so setup needs no `gh` |
| Status | `runner-warden status` shows `github   linked as <login>` |

ghcr.io accepts only classic-scope tokens, so the link asks for `repo` (read private repos) and `read:packages`; setup also asks for `admin:org` and `workflow`, which the service needs anyway. `repo` also allows writes: where that matters, give the config its own read-only fine-grained token (`--token-file`) and ghcr.io its own `read:packages` token (`registry login`). Both win over the link.

Without a terminal: `runner-warden config source --repo OWNER/NAME --path FILE [--ref BRANCH] [--interval 5m] [--yes]`, `runner-warden config source --off`, and on a new host `runner-warden setup --config-repo OWNER/NAME --config-path FILE`.

The link is kept beside the config, in `config-source.toml`, so the file in GitHub never has to say where it comes from:

```toml
repo = "my-org/infra"
path = "ci/runner-warden/config.toml"
ref = "main"                     # branch, tag or commit; written out at link time
interval = "5m"                  # how often to check (at least 1m)
# token_file = "/etc/runner-warden/my-ci/config-token"  # default: github.token_file
```

| Aspect | Behaviour |
|---|---|
| Checks | Every `interval`, and at once with `runner-warden config sync`. The branch is resolved to a commit and the file is read at that commit, so the commit shown is the one applied |
| Validation | Before the live file is touched: every check `config validate` makes, plus the same instance, `prefix` and `state_dir` as now (change those by hand), and a readable `github.token_file`. A file that fails is refused and not read again until a new commit changes it |
| Apply | The live config is kept as `config.toml.last-good` and the new one written in its place, byte for byte. If nothing in effect changed (comments, layout) that is all. Otherwise the service drains and starts again in the same process: running jobs keep going and are adopted, as on any restart, and systemd sees no restart |
| Rollback | A new version has to start. If the service stops with an error before it is up, or dies twice while starting, the last good config goes back, the commit is marked rolled back, and the service starts with the old config. A sync during startup restarts the service with the new version and is not a failed start. `runner-warden config sync --retry` tries a refused or rolled-back commit again once its cause has passed |
| Hand edits | GitHub wins: a hand edit of config.toml is replaced at the next check (logged, and shown by `config sync`). `runner-warden host add` prints the block to add to the file in GitHub instead of editing the host. To edit by hand for a while, `config source --off` first |
| Status | `runner-warden status` shows a `config` line: the source, the commit in use and the last check, or why the last version was refused. `runner-warden logs -f --grep 'config sync'` follows it |
| Access | The file is read with `token_file` if set, else the GitHub link, else the instance's token. A private repo looks "not found" to a sign-in that cannot read it. Anyone who can merge to that branch controls this host's config, which is root-equivalent: protect the branch |
| Needs | A release with config sync and its systemd unit (`runner-warden update` installs both): the unit lets the service write its own config directory |

## runner-warden Cloud

`runner-warden cloud link` links the instance to runner-warden Cloud, the
hosted dashboard, with the one-time code from the dashboard's *Add host*.
Nothing is sent anywhere until you link. The link (host token and key) is
kept in `/etc/runner-warden/<instance>/cloud-link.json`, readable by root
only; `runner-warden cloud unlink` removes it.

```toml
[cloud]
# What the dashboard may ask this host to do, whatever it says:
#   "read-only"  reports only
#   "safe"       (default) everything but actions that cannot be undone:
#                cleanup of automatic and review items, Mac cleanup, config
#                sync, drain, kill a runner, update
#   "all"        also cleanup items that need their name typed (Tart VMs,
#                base images), and only with that name sent along
actions = "safe"
# Send a running job's console output while someone has that job open in
# the dashboard (default false). See "Job output" in cloud-protocol.md.
job_logs = false
# Allow one-shot Linux diagnostic commands only with actions = "all".
# Commands can read world-readable files. Output is sent without masking.
terminal = false
```

The Linux daemon schedules automatic updates even when Cloud is unlinked.
It stores the host-wide preference and next check in
`/var/lib/runner-warden/auto-update.json`. The first upgraded instance
imports the old timer setting and disables the legacy timer. Subsequent
setup runs preserve that choice unless you pass `--auto-update=true` or
`--auto-update=false`. The Cloud **Update** dialog changes the same setting.

One instance checks for the latest stable release each day between 04:00
and 06:00 local time. A missed check runs when a daemon comes back online.
A failed lookup or installer launch retries after an hour. Only a newer
release starts the installer. It runs in a transient systemd unit so it
can replace the binary and restart all active instances.

With `job_logs = true`, opening a job in the dashboard shows its steps'
output as the runner writes it. Only that one job's output is sent, only
while it is open, and only the tail: the newest 300 lines of the steps the
runner still has on disk (it uploads a step's output to GitHub and deletes
it when the step ends). Secrets the runner knows about are already masked as
`***`, as on GitHub; anything a job prints that the runner does not know is
a secret is sent as printed. Cloud keeps it in memory for a few minutes and
never stores it. Works for every backend: Docker, Linux hosts, Mac VMs and
Windows VMs (a Linux host's agent needs this release too).

What a linked host sends and accepts is in [cloud-protocol.md](cloud-protocol.md).
