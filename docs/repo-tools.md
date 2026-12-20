# Per-repo tools

A repo says which tools its jobs need on each OS; the machine that takes the job installs the missing ones first. Status: implemented for Windows, macOS and Linux as below.

## Trust

`.github/runner-warden.yml` is untrusted: any PR can change it. So it only **names** tools. What a name installs (URL, SHA-256, script, apt packages) lives in the host config, which only the operator edits. This is the same rule as `linux.allowed_images`.

| Who | Writes | Can't |
|---|---|---|
| Host config (operator) | The catalogue: `[[windows.package]]`, `[[macos.package]]`, `[[linux.build]]` | — |
| Repo file (anyone with a PR) | Names from that catalogue | Add a URL, script, package or image; run anything else |

An unknown name is logged and skipped; the job still runs. Names are letters, digits, `.`, `-`, `_` (at most 20 per OS).

## Repo file

```yaml
# .github/runner-warden.yml
tools:
  windows: [rustup, python]
  macos: [rustup]
  linux: [android]   # one [[linux.build]] name
```

## Host config

```toml
[[windows.package]]
id = "rustup"
url = "https://static.rust-lang.org/rustup/dist/x86_64-pc-windows-msvc/rustup-init.exe"
sha256 = "…"
args = "-y --default-toolchain none"
check = "%USERPROFILE%\\.cargo\\bin\\rustup.exe"
on_demand = true          # only where a repo asks for it

[[windows.package]]
id = "Python.Python.3.12"
name = "python"           # what repos call it; default: id
on_demand = true

[[macos.package]]
name = "rustup"
check = "~/.cargo/bin/rustup"
script = "curl -fsSL https://sh.rustup.rs | sh -s -- -y --default-toolchain none"
on_demand = true

[[linux.build]]
name = "android"
packages = ["openjdk-17-jdk-headless", "unzip"]
```

| Field | Meaning |
|---|---|
| `on_demand = false` (default) | Installed on every machine of that OS, as before |
| `on_demand = true` | Installed on a machine only when a job's repo names it |
| `name` | The name repos use; defaults to `id` (Windows) and is required (macOS) |

## Before a job

| OS | What happens | Cached by |
|---|---|---|
| Windows | The named packages run through the same installer as `[[windows.package]]` (winget, or url + sha256 + check) | Per machine and package: not checked again for 30 minutes after it was found or installed |
| macOS | For each named package (and every non-on-demand one) whose `check` path is missing in the guest, run its `script` with `zsh -l -e`, as the guest user | The `check` path: one `test -e` per package per job |
| Linux | The job runs in the named `[[linux.build]]` image (built on first use, on this host and on each `[[linux.host]]`). A `[[cost]]` image or the repo's `image` wins | The image tag, which hashes the packages |

A failed install is logged and in `runner-warden status`; the job still starts and can install the tool itself. Installs on one machine run one at a time.

## Not done

| Item | Why |
|---|---|
| Several Linux tools combined into one image | Needs on-demand image composition; today a repo names one build |
| Per-job `tools` (inside `jobs:`) | Repo-level covers the cases seen so far |
| Removing on-demand packages nobody asked for | Same idea as the Rust toolchain prune; not needed yet |
