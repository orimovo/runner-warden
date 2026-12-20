# runner-warden Cloud protocol

How a runner-warden daemon talks to runner-warden Cloud. The agent is the
public `internal/cloudlink` package; the service implements the other side.
Version 1.

## Shape

- The host connects **out** over HTTPS only. Nothing listens on the host
  for Cloud, and Cloud never connects in.
- The agent runs inside the daemon and uses the local control handlers for
  host operations. The optional Linux terminal runs in an isolated service.
- Cloud is never in a job's path: if it is unreachable the daemon carries
  on, and the agent retries with backoff (5 s doubling to 2 min).

## Linking

1. In the dashboard, *Add host* gives a one-time code: 8 characters
   (shown as `ABCD-2345`), valid 15 minutes, tied to a workspace.
2. `runner-warden cloud link ABCD-2345` sends:

   `POST /agent/v1/enrol`
   ```json
   {"code":"ABCD2345","name":"home-ci","hostname":"ci-box","version":"v0.21.0","os":"linux","arch":"amd64"}
   ```
   `200` with
   ```json
   {"host_id":"h_…","workspace":"w_…","workspace_name":"orimovo","token":"<host token>",
    "key":"<host key: 64 hex characters>"}
   ```
   `404`/`410`/`401`/`403`: the code is unknown, used or expired.

   A host that is already linked to the same service and links again (a new
   code from *Add host*) also sends its old link, so the service keeps the
   host's record, with its id, history and charts, instead of adding a
   second one:
   ```json
   {"code":"…", …, "previous":{"host_id":"h_…","token":"<the old host token>"}}
   ```
   The service reuses the record when the code's workspace is the record's
   and the token matches it (a removed record is brought back), gives it a
   new token, and answers with the same `host_id`. Otherwise it ignores
   `previous` and adds a host. The old token stops working either way.
3. The daemon stores the link in `/etc/runner-warden/<instance>/cloud-link.json`
   (mode 0600). The token and the key never leave the host except as the
   bearer header and signatures, and the old token in a re-link's
   `previous`.

The service keeps only a hash of the token. It does not store the key: it
derives it from a secret of its own and the host id (HMAC-SHA256 of the host
id under `HOST_KEY_SECRET`), so a copy of the service's database can neither
act as a host nor sign a command.

`https://` is required (plain `http://` only for localhost, for development).

## Every later request

```
Authorization: Bearer <host token>
X-RW-Host: <host_id>
X-RW-Time: <unix seconds>
X-RW-Signature: hex(HMAC-SHA256(key, signing bytes))
```

Signing bytes (UTF-8, `\n` separated):

```
rw-req-v1
<METHOD>
<path, without query>
<X-RW-Time>
<hex sha256 of the body; of "" when there is none>
```

The HMAC key is the key's hex text taken as bytes, as it is (64 ASCII
bytes), not the decoded 32 bytes. The service checks the token, the
signature, and that `X-RW-Time` is within 5 minutes. A token without the key
is not enough to act as the host.

`401`, `403` or `410` on any call means the link was revoked: the agent
stops, marks the link revoked, and waits for `cloud link` again.

## Reports

`POST /agent/v1/report`

```json
{"sent_at":"2026-12-09T22:00:00Z","version":"v0.21.0","actions":"safe","terminal":false,"auto_update":"on",
 "status": { … GET /v1/status, unchanged … },
 "cleanup": [ … `cleanup --dry-run --json` hosts … ], "cleanup_at":"…"}
```

`status` is the daemon's status report as the CLI sees it: lanes, jobs,
runners and their memory, budgets, linked hosts and their disks, Mac tool
caches, config-sync state, and the GitHub link's login (never its token).
`cleanup` is sent when there is a new plan: every 15 minutes, and at once
after a `cleanup.plan` command or once a `cleanup` command's result is sent
(the host plans again, so what it removed no longer shows).

Each plan host also says what runner-warden keeps on its disk, for the
Storage page:

| Field | Meaning |
|---|---|
| `machine` | The computer whose disk `free`/`size` are (hosts on one Mac share it) |
| `inside` | The machine whose disk holds this one's (a Windows VM on a Linux host): count it there |
| `usage` | `[{kind, label, bytes, within?, unused?}]`: kinds `tart-vm`, `tart-image`, `tool-cache`, `guest-caches`, `docker-images`, `docker-build-cache`, `auto-cache`, `windows-vm`, `windows-work` |
| `used` | Total of `usage`, each byte once: an entry with `within` sits inside another (a guest's caches inside its VM's disk) |
| `items[].detail` | Where the item is and what deleting it does, in plain words |

A tart VM or image runner-warden does not use is both a `usage` entry with
`unused` and a `confirm` item, listed once per Mac.

Answer:

```json
{"interval_seconds": 60, "watching": false, "log_job": "123456"}
```

The agent reports again after `interval_seconds` (10 to 300; the service
asks for 10 while someone has the host open, 60 otherwise), and at once
after any command.

While someone has the host open (`watching`), `status` also carries
`job_steps`: each running job's steps from GitHub, keyed by the status's
`job_id` (runner-warden's own id, not GitHub's). The agent lists each active
run's jobs at most every 8 seconds and finds the job by its runner, then by
a name only one job in the run has:

```json
"job_steps": {"123456": [{"number":1,"name":"Set up job","status":"completed",
  "conclusion":"success","started_at":"…","completed_at":"…"},
  {"number":2,"name":"Build","status":"in_progress","started_at":"…"}]}
```

### Job output

`log_job` is set while someone has that job (by the status's `job_id`) open
in the dashboard. Each later report then carries `job_log`, and the agent
reports every 3 seconds instead of `interval_seconds`, until an answer
leaves `log_job` out:

```json
"job_log": {"job_id":"123456","at":"…",
  "sections": [{"id":"<timeline record id>","started_at":"…",
    "lines":["##[group]Run make test","ok  ./...", "…"],"truncated":true}]}
```

Sections are the steps whose console pages are still on the runner
(`_diag/pages`; the runner uploads and deletes a page when it is full or
its step ends), oldest first, with the newest 300 lines in all, 500
characters a line, timestamps and colour codes removed. `started_at` is
the section's first line's time: the service matches it to a step from
`job_steps` by when the step ran. The runner has already replaced the
secrets it knows with `***`.

If the host has `cloud.job_logs` off (the default), `job_log` is
`{"job_id":"…","at":"…","off":true}` and no output is sent. If the job is
not running there or its output cannot be read, `error` says why. The
service keeps the output in memory only, never in its database.

**Never sent:** the GitHub token and `github-link.json`, registry
credentials, SSH keys, secrets in the config, job environment. Job output
only as above: with `cloud.job_logs` on, for the one job someone has open.

## Commands

`GET /agent/v1/commands?wait=25&report=1` is a long poll: the service holds
it up to `wait` seconds and answers

```json
{"commands":[{"id":"cmd_…","host_id":"h_…","action":"cleanup",
  "args":"{\"items\":[\"home-ci/images\"]}","actor":"kyle@…",
  "issued_at":1796853600,"expires_at":1796853720,"signature":"<hex>"}]}
```

With `report=1` the agent says it acts on `{"commands":[],"report":true}`:
someone has just opened a page and the last report is old, so the agent
reports at once. Its next poll leaves `report=1` out, so the service holds
it while that report is on its way. The query string is not signed.

`args` is a JSON object written as text, so the bytes signed are the bytes
sent. Each command is signed with the host's key, hex HMAC-SHA256 over:

```
rw-cmd-v1
<id>
<host_id>
<action>
<issued_at>
<expires_at>
<hex sha256 of the args text>
```

The agent refuses (and reports as refused, changing nothing) a command that:

- does not verify with the host's key, or names another host;
- lives longer than 2 minutes, has expired, or was issued more than a minute
  in the host's future;
- was already run (by `id`);
- has arguments it does not know;
- needs more than the host's `cloud.actions` allows.

### Actions and tiers

| Action | Args | Tier |
|---|---|---|
| `report` | | read |
| `cleanup.plan` | | read |
| `cleanup` | `{"items":["host/id",…],"delete":["name",…]}` | the highest class among the items, from the host's own fresh plan |
| `mac.cleanup` | `{"host":"kyle-mac"}` (optional) | auto |
| `config.sync` | | auto |
| `config.propose` | `source`, `commit` and `changes` | review |
| `github.login` | | review |
| `terminal.run` | `{"command":"uname -r"}` | confirm, also requires `cloud.terminal` |
| `drain` | `{"on":true}` | review |
| `runner.kill` | `{"runner":"name"}` | review |
| `update.schedule` | `{"enabled":true}` | review |
| `update` | `{"version":"v0.21.0"}` | review |

`cleanup` items must be in the host's current dry-run plan; the dashboard's
idea of an item's class is ignored. An item of class `confirm` (a Tart VM or
base image) also needs its exact name in `delete`, as the CLI asks for it to
be typed. Nothing in the `confirm` class ever runs automatically.

`cloud.actions` on the host:

| Value | Allows |
|---|---|
| `read-only` | read |
| `safe` (default) | read, auto, review |
| `all` | read, auto, review, confirm |

### Host updates

The dashboard limits both actions to owners and admins. `update` starts
the existing verified release installer for an explicit tag. Success means
the installer started. Check the version in a subsequent report to confirm
installation. Updates affect all instances sharing the binary.

The report field `auto_update` describes the built-in host-wide schedule.
Values are `on`, `off` and `unavailable` (also the default when absent).
`update.schedule` persists the enabled setting in Runner Warden. The daemon
checks for stable releases independently of Cloud and uses the existing
release installer only for newer versions.

### Isolated terminal

The top-level report field `terminal` is true only on Linux with both
`actions = "all"` and `terminal = true` under `[cloud]`. Missing means off.
This reports permission. Launch still requires a working systemd manager
that accepts the isolation settings. The agent refuses empty commands,
NUL characters and commands longer than 2048 UTF-8 bytes.

Each signed request starts a fresh non-interactive `/bin/sh` under a
transient systemd user identity. The agent pipes the script to stdin.
The service has no network or home access, hides other users' processes,
has private temporary directories and devices, and can read world-readable
host files outside protected paths. Output goes to Cloud without masking.
The service gets 30 seconds, 128 MiB of memory, 32 tasks and half a CPU.
There is no fallback to running the command as the daemon.

Results use the original `command_id`. The agent combines stdout and stderr
and keeps the first 32 KiB. A nonzero exit keeps the same output fields
with `ok=false`. Launcher failures and timeouts can omit `output`.

```json
{"command_id":"cmd_…","ok":true,"output":{"text":"6.8.0\n","exit_code":0,"truncated":false}}
```

### Draft config pull requests

On safe and all hosts, an up-to-date sync report can include
`config_editor` with the linked `owner/repo/path@ref`, full commit SHA
and string values for five keys in TOML table `[limits]`. The
`config.propose` command echoes that source and commit and passes only
changed values in `changes`. Supported keys are `memory_budget`,
`default_job_mem` (positive whole MiB or GiB), `max_runners`, `lanes`
and `max_parked`.

Agents supporting Cloud access proposals also report three strings for
`[cloud]` together. These are `cloud_actions` (maps to `actions`, one of
`read-only`, `safe`, `all`), `terminal` and `job_logs` (each `true` or `false`).
Enabling the terminal requires all actions. Review permissions before
merging. Read-only mode prevents subsequent Cloud proposals.

The host verifies the branch tip, fetches the file at the reviewed SHA,
checks the full edited config and creates a new branch and draft PR.
The credential needs write access to contents and pull requests. The
result contains only `number` and `url`. A moved branch requires a fresh
sync and review. Normal config sync takes effect after merge.

### GitHub sign-in

Reports advertise `github_login` as `device`, `token_file` or
`unavailable`. Only `device` supports remote sign-in.

A workspace owner or admin can request `github.login` on the host page.
The host starts GitHub device authorization and posts the user-facing
code to `/agent/v1/progress` with `command_id`, `user_code` and `expires_in`
(seconds). Cloud keeps this code in memory only, visible to the requesting
admin until expiry or completion. The admin enters it at
[GitHub](https://github.com/login/device) and approves access for
`repo` and `read:packages`.

The host polls GitHub directly. The private device code and access token
never go to Cloud. The host verifies the account, replaces its local
`github-link.json` (mode 0600), wakes config sync, and returns only
`{"login":"…"}` as command output. This also changes the linked account
used for ghcr.io. A config source with its own `token_file` takes
precedence, so the host rejects this action and directs the admin to
update that file locally.

### Results

`POST /agent/v1/results`

```json
{"command_id":"cmd_…","ok":true,"output":{…}}
{"command_id":"cmd_…","refused":true,"error":"this host allows \"safe\" actions…"}
{"command_id":"cmd_…","error":"docker: …"}
```

`refused` means nothing was changed.

### Progress

While a `cleanup` runs, the agent sends its progress so the dashboard can
draw a bar. It runs the picked items one at a time, in the plan's order,
and sends `POST /agent/v1/progress` before each item and once at the end:

```json
{"command_id":"cmd_…","done":1,"total":3,"bytes":8000000000,
 "total_bytes":20000000000,"freed":7400000000,
 "current":"kyle-mac/caches","label":"guest caches",
 "steps":[{"item":"home-ci/images","label":"unused Docker images","freed":7400000000}]}
```

`lines` are the commands the current item has run so far (`docker image
rm …`, `docker builder prune …`, `tart exec … rm -rf …`, `tart delete …`);
each finished step keeps its own `lines`, at most 300. While an item runs,
new lines are sent about once a second.

`bytes` and `total_bytes` are the plan's sizes (an item that can't be sized
counts 0); `freed` is measured. Each send carries everything so far, so a
lost one costs nothing. Sends are best effort: an error doesn't stop the
command, and the service answers `204`. The result still follows as usual.

## Test vectors

With key `abab…ab` (`ab` 32 times):

- Request `POST /agent/v1/report`, time `1796853600`, body `{"a":1}`:
  `011431595532418d51264a7ddfbab8cb0efe6fbc0aee56527d584dbda71d3764`
- Command `cmd_1` for `h_1`, action `drain`, args `{"on":true}`, issued
  `1796853600`, expires `1796853720`:
  `76fd80e0a4a42f685a2cde52704d4d47547f18897dee7e830e3106dc1523cbbe`

`internal/cloudlink`'s `TestSigningVectors` and the service's own agent
tests check the same values, so a change to the signed text fails on both
sides.

## Unlinking

`runner-warden cloud unlink` sends `POST /agent/v1/unlink` (best effort)
and deletes the link file. Removing the host in the dashboard revokes the
token; the next call gets `401` and the agent stops.
