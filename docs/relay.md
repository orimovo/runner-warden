# Relay through runner-warden Cloud (design)

Status: **design only, not built.** Security review done 2026-12-20 (see
[Security review](#security-review)); its design changes D14–D20 are in this
doc. The build must ship the [required tests](#required-tests).

⏸ **On hold (2026-12-20, user decision).** Cloud is to be built on
kscript-lang, not C# KScript, and kscript-lang lacks what the relay needs.
The runner-warden side waits too.

| Restart condition | Needed for |
|---|---|
| kscript-lang release with WebSocket server routes: header middleware that refuses before upgrade, send/close one socket with custom codes, close sockets from an HTTP request, ≥48 KiB text frames, per-socket timers, a test client with headers | Transport, Pairing (D19), Limits, Revocation |
| kscript-lang Ed25519 verify | machine handshake signatures (D17) |
| OIDC `auth_time` / `sub` with `prompt=login`, `max_age=0` | D9, D20 |
| runner-warden-cloud migrated to kscript-lang | building the Cloud side |

kscript-lang plan steps (orimovo/kscript-lang#160): WebSocket routes 22,
timers and test client 23, Ed25519 20, OIDC 21, release fixture 25. The key
check polls (`204` at once, every 2 s), so no long-poll is needed.
Binary frames are step 26 (after 22, 23) and not part of the restart:
stream sockets declare `X-RW-Frames: 1` (base64 text, at the restart) or `2`
(binary, once step 26 lands); Cloud converts when the two sides differ, so
both work during the switch (D12).

Then: Cloud side first, then `join` and the relay dialer here, then one real
machine (ovh-ci-1) with `transport = auto`. Binary frames (D12) don't block
the restart.

Labels: **Agreed** = the user asked for it (2026-12-20). **Proposed** = this
doc's suggestion, open to change. **Open** = needs a decision.

## Goal

Today the warden (e.g. `home-ci`) reaches each machine over SSH, through
Tailscale, and someone sets up SSH by hand on each one. With the relay, a
machine dials **out** to Cloud and keeps that connection open. Cloud passes
traffic between it and the warden. No inbound port, no Tailscale, no SSH set
up by hand.

| Term | Means |
|---|---|
| warden | the daemon that schedules jobs (today `home-ci`), already linked to Cloud |
| machine | a host the warden drives: `[[linux.host]]`, `[[windows.host]]`, `[[macos.host]]` |
| Cloud | runner-warden-cloud, a KScript app |

## Decisions

| # | Decision | Status |
|---|---|---|
| D1 | Enrol: "Add machine" in Cloud, signed in with an Orimovo passkey, gives a one-time code; `runner-warden join <code>` gives the machine its own token | Agreed |
| D2 | Transport: one outbound WebSocket, not the 25 s long-poll | Agreed |
| D3 | End to end: the machine trusts only the warden's key from enrolment; a hacked Cloud can drop traffic, never run anything **on a machine**. It can still send the warden's own Cloud commands up to `cloud.actions` ([cloud-protocol.md](cloud-protocol.md)), as today | Agreed |
| D4 | Fallback: SSH direct while it answers; relay when it doesn't | Agreed |
| D5 | Carry **SSH itself** over the relay, so SSH's keys give D3 | Agreed |
| D6 | One WebSocket per SSH connection, paired in Cloud by a one-use stream id | Agreed |
| D7 | Phase 1 forwards to the machine's own sshd (OpenSSH, Remote Login stay). A built-in SSH server is phase 2 | Agreed |
| D8 | `join` checks keys: both sides show a 6-digit code from a commitment exchange (see [Key check](#key-check-d8-d14)); the user confirms it on the machine and types it on the warden (T7) | Agreed; mechanism D14 |
| D9 | "Add machine" needs a fresh passkey sign-in | Agreed |
| D10 | home-ci's own Cloud link stays on long-poll | Agreed |
| D11 | Check Caddy passes WebSockets during the build | Agreed |
| D12 | Ask kscript-lang for binary WebSocket messages; base64 until then | Agreed |
| D13 | Per-host `transport = auto \| ssh \| relay` | Agreed |
| D14 | Short code with commitment, covering the machine's **sshd host key** (security review A1) | Agreed |
| D15 | Warden approves: a joined machine stays pending until `runner-warden host approve <id>` with the typed code; no Cloud config PRs for relay hosts (B) | Agreed |
| D16 | `join` appends one restricted, marked authorized_keys line and never removes others; user defaults to the `sudo` caller (C) | Agreed |
| D17 | The long-running relay agent runs unprivileged; only `join` is elevated (D) | Agreed |
| D18 | Relay host keys are pinned at approval, one pin per machine for both paths, never trust-on-first-use | Agreed (review, executed High) |
| D19 | Streams pair exclusively: one bound socket per side, no rooms or broadcast | Agreed (review, executed High) |
| D20 | Fresh passkey: `prompt=login`, `max_age=0`; Cloud checks `auth_time` and `sub` (closes Q2) | Agreed |

Decided by the user on 2026-12-20 (D5–D13; D14–D20 after the security review).

## Why SSH over the relay (D5)

Every remote call already goes through one function: `sshExec.dial` in
`internal/backend/winvm/ssh.go` (x/crypto/ssh, a fresh connection per
call). Linux, WSL, Windows and Mac hosts, `host add` and `doctor` all use it.

| Option | Work | End-to-end security | Verdict |
|---|---|---|---|
| A. SSH bytes through the relay | swap the `net.Dialer` for a relay dialer; backends unchanged | SSH: warden key signs, machine host key pinned, Cloud sees ciphertext only, replay impossible | **Agreed (D5)** |
| B. New signed command protocol | redo every backend's remote calls (docker, tart exec, PowerShell, file copy) as typed messages | Ed25519 per message, our own replay and ordering rules | Too much new code, more to get wrong |

Option A meets D3 with nothing new to invent: SSH user auth is a signature by
the warden's key, and the session is encrypted and MACed. Cloud only forwards
opaque frames.

## Enrol (D1)

| Step | Where | What happens |
|---|---|---|
| 1 | Cloud | Owner/admin signs in again with an Orimovo passkey (fresh, D9, D20), picks the warden, clicks **Add machine**. Code: 8 chars, 15 min, one use, tied to that warden (same shape as host link codes), stored as `HMAC(CODE_SECRET, code)` |
| 2 | machine | `sudo runner-warden join ABCD-2345 [--user <name>]` (Windows: elevated; Mac: as the tart user). It makes an Ed25519 machine key locally and reads the sshd Ed25519 host key |
| 3 | machine → Cloud | `POST /agent/v1/machines/join` with code, name, OS, arch, machine public key, sshd host key, commitment C (D14) |
| 4 | Cloud → machine | machine id, machine token, **warden's relay public key**; the machine is now *pending* |
| 5 | both | Key check (D14): both sides show the same 6 digits. The machine asks the user to confirm. No match or no answer: nothing is stored on either side |
| 6 | machine | Stores token + warden key (R7 below), appends the warden key line (D16), installs the unprivileged agent (D17), opens the control socket |
| 7 | warden | `runner-warden host pending` lists it; `runner-warden host approve <id>` asks for the 6 digits, then pins the sshd host key in warden state (D18) and writes the config entry. Cloud never proposes relay hosts by config PR (D15) |

The warden's relay key is the SSH key it already uses (`windows.ssh_key_file` by default); it
sends the public half to Cloud when it links. The machine token only opens
the WebSocket; on its own it can run nothing.

Steps 3 and 4 pass keys through Cloud, so step 5 checks them (D8, T7). The
code that counts is shown by the warden itself (`host pending`/`host
approve`) and by `join`, never only by a Cloud page, which a hacked Cloud
could fake.

### Key check (D8, D14)

A plain hash of the two keys cut to 6 digits is not enough: Cloud relays
both keys, so it could pick a fake key and try keys until the codes match
(2^20 tries). The commitment stops that:

| Step | From → to (via Cloud) | Sends |
|---|---|---|
| 1 | machine → warden | sshd host key H, machine key M, C = SHA-256(H ‖ M ‖ Nm), Nm a 256-bit random nonce |
| 2 | warden → machine | warden key W, nonce Nw (256-bit random) |
| 3 | machine → warden | Nm; the warden checks it against C and stops on a mismatch |
| 4 | both | code = 6 digits from SHA-256("rw-sas-v1" ‖ W ‖ H ‖ M ‖ Nw ‖ Nm ‖ machine id ‖ warden id) |

A hacked Cloud gets one 1-in-a-million guess per join, and a failed guess is
a visible failed join. The key the warden pins is H, the one sshd shows.
Unattended installs skip the code with full fingerprints: `join
--warden-key SHA256:…` on the machine and `host approve --host-key
SHA256:…` on the warden.

### authorized_keys (D16)

| Rule | Detail |
|---|---|
| User | `--user <name>`; default the `sudo` caller; root only with `--user root`. Windows admins: `administrators_authorized_keys` (ACL SYSTEM + Administrators) |
| Line | `restrict,from="127.0.0.1,::1[,<warden's direct address>]" ssh-ed25519 … runner-warden:<warden id>`. Nothing runner-warden runs needs a pty or port forwarding |
| Others | Appended; other lines are never touched. `join` again replaces only its own marked line; `runner-warden leave` removes it |

### Agent and token (D17)

`join` runs elevated; the agent it installs does not.

| OS | Agent runs as | Token file |
|---|---|---|
| Linux | systemd `DynamicUser` / dedicated user | 0600, owned by the agent user |
| Windows | `NT SERVICE\runner-warden-relay` | ACL agent account + SYSTEM + Administrators, inheritance off |
| Mac | launchd agent as the tart user | 0600 in `~/Library/Application Support/runner-warden` |

The agent refuses a token file others can read. It signs its handshake
(`X-RW-Time`, `X-RW-Signature`) with the machine key; Cloud stores the
public key and the token's SHA-256 only.

### Host-key pinning (D18)

Today `sshExec.dial` trusts a host key on first use, keyed by the dial
address. A relay dial would be a new address, so its first connect would
trust whatever answers: a hacked Cloud or a stolen machine token could pose
as the machine and get commands and stdin secrets. So for relay-enrolled
hosts:

- one known_hosts entry per machine, keyed `rw-host:<name>`, written by
  `host approve` and used by **both** paths;
- the relay dial uses a strict callback (no first-use add) and
  `HostKeyAlgorithms = [ssh-ed25519]`; no pin means the dial fails.

`auto` can then switch paths without switching keys: forcing the relay by
blocking SSH only costs availability.

## Transport (D2, D6)

| Option | Fits? |
|---|---|
| Long-poll (today) | No. Command latency is in fact ≤1 s (Cloud checks the DB each second), but SSH needs a full-duplex byte stream with many small round trips |
| SSE | Server→client only; client→server would need a POST per frame. Two channels for one stream |
| **WebSocket** | Full duplex, one connection, KScript 0.71 has `Socket` routes. **Agreed** |

Flow:

| Socket | Opened by | Lives | Carries |
|---|---|---|---|
| `wss://…/agent/v1/relay/control` | machine | always; redial 1 s doubling to 1 min | Cloud → machine: `{"open":"s_…"}`. Pings every 30 s |
| `wss://…/agent/v1/relay/stream/s_…` (warden side) | warden, per SSH dial | one SSH connection | base64 SSH bytes |
| `wss://…/agent/v1/relay/stream/s_…` (machine side) | machine, on `open` | same | base64 SSH bytes, piped to sshd (phase 1) or the built-in server (phase 2) |

Pairing (D19), not rooms or broadcast (the trial's rooms send every byte to
any extra socket on the same id):

| Step | What happens |
|---|---|
| 1 | Warden opens `stream/new?machine=m_…` (token + request signature) |
| 2 | Cloud mints `s_` + 128 random bits, binds it to {workspace, warden id, machine id}, sends `{"open":"s_…"}` to that machine's control socket only |
| 3 | Machine opens `stream/s_…`; its token and signature must prove the bound machine |
| 4 | One socket per side; a second is refused (close 4409). The id is spent on pairing, or after 30 s unpaired |
| 5 | Cloud sends `{"paired":true}` to the warden; nothing is forwarded before it. Then frames pass unread |

`open` carries only the stream id. The agent connects only to the sshd
address fixed at `join` (default 127.0.0.1:22), never one from Cloud.
Control messages other than `open`/`ping`, or over 4 KiB, are dropped and
logged.

### Limits

| Limit | Value | Enforced by |
|---|---|---|
| Handshake | refused before upgrade without valid token + signature | Cloud |
| Text frame | ≤ 48 KiB (32 KiB of SSH bytes is 43,692 base64 chars); bigger closes 1009 | Cloud, both ends |
| Pending ids | 8 per warden | Cloud |
| Open streams | 16 per machine, 64 per warden | Cloud |
| Idle stream | 5 min (SSH keepalive is 30 s) | Cloud |
| Control socket | one per machine; newest replaces oldest; flapping shown in the dashboard | Cloud |
| Throughput | per-workspace byte budget; excess closes the stream | Cloud |
| Join | `throttle:10` (as `enrol`), at most 5 pending machines per warden | Cloud |
| Cloud restart | drops all streams; the warden's next dial retries | — |

### Revocation

Removing a machine deletes its token hash, closes its control, stream and
pending sockets and spends its pending ids. The warden marks the host
unreachable and drops the pin on its next poll. `runner-warden leave` on
the machine removes the key line. Warden key rotation (T8) lists machines
still holding the old key.

### KScript limits found in the trial

| Limit | Effect | Workaround |
|---|---|---|
| Text frames only (binary closes with 1003) | base64: +33% bytes | base64 for now; binary messages requested from kscript-lang (D12) |
| 1 MB per message | none | send ≤32 KiB frames |
| Sockets are in-process | needs one Cloud server, or a shared bus later | Cloud has one server today |
| `@connect()` test client takes `bearer:` only, no other headers | tests | enough for token auth |

## Fallback (D4)

| `transport` (per host, new, D13) | Behaviour |
|---|---|
| `auto` (default once enrolled) | Dial SSH at `address` first (short timeout, 5 s). On failure use the relay. Remember the last good path for 5 min, re-probe direct each minute (existing probe) |
| `ssh` | Today's behaviour; no relay |
| `relay` | Relay only; `address` may be empty |

A Cloud outage only matters for `relay` hosts and for `auto` hosts that SSH
can't reach. Running jobs keep going: runners talk to GitHub directly; only
the warden's next command to that machine waits. Probes mark the host
unreachable as today, so no new jobs go to it.

## Migration

| Entry | Today | After `join` |
|---|---|---|
| `[[linux.host]]` | `address`, `ssh_user`, `exec` | add `relay = "m_…"`, `transport = "auto"`. `exec` unchanged (WSL still `wsl -d … --`) |
| `[[windows.host]]` | `address`, `ssh_user`, OpenSSH set up by `host-script` | add `relay`; still needs OpenSSH Server (but no firewall/Tailscale); the phase 2 built-in server would drop it |
| `[[macos.host]]` | Remote Login + key | add `relay`; `join` runs as the tart user |
| `[[shared_machine]]` | host names | unchanged (one `join` per PC, both host entries share the `relay` id) |

Steps per machine: run `join`, check `runner-warden status` shows `via relay`
when you block SSH, then later drop `address`. Hosts without `relay` keep
working as today.

## Threat model

| # | Threat | Mitigation |
|---|---|---|
| T1 | Hacked Cloud sends commands to a machine | It has no warden private key: SSH auth fails. It can only drop or delay streams (availability). It can still send the warden's own Cloud commands up to `cloud.actions` (D3) |
| T2 | Hacked Cloud reads traffic | SSH encryption end to end; Cloud sees ciphertext |
| T3 | Replay of captured frames | SSH session keys are per connection; a replayed stream fails the key exchange. Stream ids are one use |
| T4 | Denied / malformed input | Handshake without valid token → 401. Unknown stream id, second pairing, frame >1 MB, non-base64 → close. Machine accepts only `open` messages on control, nothing else |
| T5 | Stolen machine token | Needs the machine key too (signed handshake). Even with both: answers streams as that machine only, and the warden's pin (D18) refuses its host key. Rotate by `join` again |
| T6 | Stale token / removed machine | See [Revocation](#revocation): token hash deleted, control, stream and pending sockets closed, pin dropped, next dial 401. Machine stops and says to `join` again |
| T7 | Hacked Cloud **at enrolment** swaps keys | D8/D14: commitment code on both sides, typed on the warden (D15); a swapped key gives a different code and nothing is stored. Fingerprint flags for unattended installs |
| T8 | Warden key leaked | Rotate on the warden; it pushes the new key to each machine over SSH (old key signs the change), then revokes the old one. Machines not reachable keep the old key until reached: list them |
| T9 | Resource exhaustion | See [Limits](#limits) |
| T10 | Passkey step bypass | "Add machine" needs a fresh passkey sign-in (D9, D20) |
| T11 | Hacked Cloud or stolen token answers the first relay dial | Pinned at approval, never trust-on-first-use (D18) |
| T12 | Extra socket joins a stream | Exclusive bound pairing (D19) |
| T13 | Hacked Cloud points the agent elsewhere | `open` has no target; agent dials only its fixed sshd (D19) |
| T14 | Forced downgrade under `auto` | Same pin on both paths (D18): availability only |
| T15 | Rogue or invented pending machine | Warden approval with typed code; no Cloud config PRs for relay hosts (D15) |

## Trial

Branch `feat/relay-trial` in runner-warden-cloud, folder `trials/relay`
(throwaway, no PR). kscript 0.71.0 built from source, macOS, localhost only.

```bash
kscript test                     # in trials/relay: 2 passed
kscript serve                    # port 8099
N=3000 IDLE=70 node client.mjs   # Node 24 WebSocket client
```

| Check | Result |
|---|---|
| Handshake without bearer | 401 |
| HTTP POST → push to machine socket | p50 1.6–2.0 ms, p95 2.1–3.2 ms |
| Warden → Cloud → machine → back | p50 0.3–0.4 ms, p95 0.5–0.7 ms |
| 3000 × 32 KiB base64 frames | all intact, ≈290 MiB/s |
| Binary frame | closed, 1003 |
| 70 s idle then push | still open, push in 4 ms |

Not tested: through Caddy/TLS on the real server, real WAN latency, many
machines at once, SSH actually running over it.

## Left for later

| # | Question | When |
|---|---|---|
| Q3 | Phase 2 built-in SSH server: which account runs commands on Windows (SYSTEM or an admin user) and on the Mac (tart user)? | Phase 2 |

Q2 (fresh passkey) is closed by D20; see [Fresh passkey](#fresh-passkey-d9-d20).

## Fresh passkey (D9, D20)

account.orimovo.co.uk can prove it. "Add machine" starts
`@openid_start('/machines/new', { prompt: 'login', max_age: '0' })` and
keeps a step-up flag and its start time in the session. The provider then
signs the person in again after the request and adds `auth_time` (KScript
provider `OidcProvider.Authorize.cs`, `Token.cs`; node oidc-provider the
same). `amr` is always `["pop","mfa"]`, so it proves nothing about freshness.

The KScript client checks nonce, expiry and `sub` but **not** `auth_time`,
so Cloud's callback must:

- accept only `sub` equal to the signed-in user;
- accept only `claims.auth_time ≥` the step-up start time;
- allow Add machine once, within 5 minutes, owner/admin only, by a
  CSRF-protected POST.

## Security review

Independent review, 2026-12-20, against runner-warden main 4bab106,
runner-warden-cloud main and the `feat/relay-trial` trial. **static** = read;
**executed** = run (commands below).

| Sev | Kind | Finding | Change |
|---|---|---|---|
| High | executed | First relay connect trusts any host key (`sshExec.dial` is TOFU keyed by dial address) | D18 |
| High | static | A short code hashed from the keys can be ground by a hacked Cloud; it covered the `join` key, not the sshd host key | D14 |
| High | static | Only the machine confirmed; a Cloud config PR could add an unchecked machine | D15 |
| High | executed | Trial rooms send every byte to any extra socket on the same id, both directions | D19 |
| Medium | static | Stream-open flow unspecified (who mints ids, binding, frames before pairing) | D19, [Transport](#transport-d2-d6) |
| Medium | static | `open` must never carry a target host or port | D19 |
| Medium | static | authorized_keys "only allowed key" ambiguous; Linux user defaults to root | D16 |
| Medium | static | Long-running agent ran as root/SYSTEM; no check the token file stays private | D17 |
| Medium | static | D3 overclaimed: a hacked Cloud can already sign the warden's own Cloud commands | D3 wording, T1 |
| Medium | static | Removal left streams, pins and the key line behind | [Revocation](#revocation) |
| Medium | static | T9 limits had no numbers | [Limits](#limits) |
| Low | executed + static | Join code: 40 bits, guessing 1.4e-10 per IP per code; but stored as plain SHA-256, so a DB copy cracks a live code | `HMAC(CODE_SECRET, code)` |
| Low | static | Q2: `auth_time` not checked by the KScript client | D20 |
| Low | static | Forced downgrade under `auto` | D18 (availability only) |
| Low | static | Machine bearer token alone opened its socket | Signed handshake |
| Info | static | Pre-existing: direct SSH is TOFU on first connect | none |

Executed:

| Check | Command | Result |
|---|---|---|
| Relay TOFU | throwaway probe test of `tofuCallback` in `internal/backend/winvm`, `go test ./internal/backend/winvm/ -run Probe -v` | a key under a new host string accepted while the address was pinned to another |
| Trial fan-out | trial via `git archive`, kscript built from source, extra test, `KScript test` | extra warden and extra machine sockets both got the bytes |
| Code entropy | `python3 -c "import math;print(8*math.log2(32))"`, `python3 -c "print(150/32**8)"` | 40.0; 1.36e-10 |

Not tested: real SSH over the relay, Caddy/TLS, Windows ACLs, provider
behaviour at runtime.

### Required tests

| Test | Repo | Asserts |
|---|---|---|
| `TestRelayDialRefusesUnpinnedHostKey` | runner-warden | relay dial with no pin fails; nothing written to known_hosts |
| `TestRelayAndDirectShareOnePin` | runner-warden | a key pinned on one path is required on the other |
| `TestAutoFallbackKeepsPin` | runner-warden | direct blocked → relay, same pin; another key fails, no TOFU |
| `TestSASCommitmentMismatchAborts` | runner-warden | wrong Nm or swapped W/H/M → mismatch, nothing stored |
| `TestSASCoversSSHDHostKey` | runner-warden | changing only H changes the code |
| `TestHostApproveRequiresTypedSAS` | runner-warden | pending until the right code; wrong code leaves it pending |
| `TestConfigProposeRejectsRelayKeys` | runner-warden | `config.propose` with `relay`, `transport` or a host key refused |
| `TestAgentIgnoresTargetFromCloud` | runner-warden | `open` with extra host/port still dials only the fixed sshd |
| `TestJoinAppendsRestrictedMarkedKey` | runner-warden | other lines kept; `restrict`, `from=`, marker; re-join replaces only it; `leave` removes it |
| `TestJoinRefusesRootWithoutFlag` | runner-warden | default user is the `sudo` caller; root needs `--user root` |
| `TestAgentRefusesReadableToken` | runner-warden | readable token (Windows: Users ACE) → agent stops with an actionable error |
| relay: second socket on a stream is refused | Cloud | second warden or machine socket gets 4409; the first keeps working |
| relay: stream id is bound | Cloud | another warden's, machine's or workspace's token cannot open or join it |
| relay: id expires and is spent | Cloud | unpaired after 30 s or reused after pairing fails |
| relay: nothing forwarded before paired | Cloud | warden frames before `paired` are refused |
| relay: removing a machine closes its streams | Cloud | control, paired, pending sockets close; next handshake 401 |
| relay: limits | Cloud | frame > 48 KiB closes 1009; 9th pending, 17th stream refused; idle 5 min closes |
| relay: handshake needs signature | Cloud | valid token without valid `X-RW-Signature` → 401 |
| enrol: code hash is keyed | Cloud | stored hash ≠ sha256(code) |
| add machine: needs fresh passkey for this user | Cloud | missing/old `auth_time`, other `sub`, or second use → refused |
