# Relay through runner-warden Cloud (design)

Status: **design only, not built.** ⚠️ It touches auth, enrolment and host
commands: a separate security review must sign it off before any code.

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
| D2 | Transport: one outbound WebSocket, not the 25 s long-poll | Agreed (WebSocket over SSE: Proposed, see [Transport](#transport)) |
| D3 | End to end: the machine trusts only the warden's key from enrolment; a hacked Cloud can drop traffic, never run anything | Agreed |
| D4 | Fallback: SSH direct while it answers; relay when it doesn't | Agreed |
| D5 | Carry **SSH itself** over the relay, so SSH's keys give D3 | Proposed |
| D6 | One WebSocket per SSH connection, paired in Cloud by a stream id | Proposed |
| D7 | Phase 1 forwards to the machine's own sshd (OpenSSH, Remote Login stay). A built-in SSH server is phase 2 | Agreed |
| D8 | `join` checks keys: the warden shows a short code, the user confirms the same code on the machine (T7) | Agreed |
| D9 | "Add machine" needs a fresh passkey sign-in | Agreed |
| D10 | home-ci's own Cloud link stays on long-poll | Agreed |
| D11 | Check Caddy passes WebSockets during the build | Agreed |
| D12 | Ask kscript-lang for binary WebSocket messages; base64 until then | Agreed |
| D13 | Per-host `transport = auto \| ssh \| relay` | Agreed |

Decided by the user on 2026-12-20 (D7–D13). ⚠️ A separate security review is
still required before any build.

## Why SSH over the relay (D5)

Every remote call already goes through one function: `sshExec.dial` in
`internal/backend/winvm/ssh.go` (x/crypto/ssh, a fresh connection per
call). Linux, WSL, Windows and Mac hosts, `host add` and `doctor` all use it.

| Option | Work | End-to-end security | Verdict |
|---|---|---|---|
| A. SSH bytes through the relay | swap the `net.Dialer` for a relay dialer; backends unchanged | SSH: warden key signs, machine host key pinned, Cloud sees ciphertext only, replay impossible | **Proposed** |
| B. New signed command protocol | redo every backend's remote calls (docker, tart exec, PowerShell, file copy) as typed messages | Ed25519 per message, our own replay and ordering rules | Too much new code, more to get wrong |

Option A meets D3 with nothing new to invent: SSH user auth is a signature by
the warden's key, and the session is encrypted and MACed. Cloud only forwards
opaque frames.

## Enrol (D1)

| Step | Where | What happens |
|---|---|---|
| 1 | Cloud | Owner/admin signs in again with an Orimovo passkey (fresh, D9), picks the warden, clicks **Add machine**. Code: 8 chars, 15 min, one use, tied to that warden (same shape as host link codes) |
| 2 | machine | `sudo runner-warden join ABCD-2345` (Windows: elevated; Mac: as the tart user). It makes an Ed25519 machine key locally |
| 3 | machine → Cloud | `POST /agent/v1/machines/join` with code, name, OS, arch, machine public key |
| 4 | Cloud → machine | machine id, machine token, **warden's relay public key** and its fingerprint |
| 5 | machine | Shows the short code (D8) and waits for the user to confirm it matches the warden's. No match or no answer: nothing is stored. Then stores token + warden key (0600 / SYSTEM-only ACL), adds the warden key as the only allowed SSH key, installs itself as a service, opens the control socket |
| 6 | warden | Gets the new machine (id, kind, machine host key) in its next Cloud poll; `runner-warden host add --relay <id>` writes the config entry (or Cloud proposes it via config PR) |

The warden's relay key is the SSH key it already uses (`windows.ssh_key_file` by default); it
sends the public half to Cloud when it links. The machine token only opens
the WebSocket; on its own it can run nothing.

Steps 4 and 6 pass keys through Cloud, so step 5 checks them (D8, T7). The
short code is derived from the warden key and the machine key together, and
the one that counts is shown by the warden itself (`runner-warden host
pending`), not only by a Cloud page, which a hacked Cloud could fake.

## Transport (D2, D6)

| Option | Fits? |
|---|---|
| Long-poll (today) | No. Command latency is in fact ≤1 s (Cloud checks the DB each second), but SSH needs a full-duplex byte stream with many small round trips |
| SSE | Server→client only; client→server would need a POST per frame. Two channels for one stream |
| **WebSocket** | Full duplex, one connection, KScript 0.71 has `Socket` routes. **Proposed** |

Flow:

| Socket | Opened by | Lives | Carries |
|---|---|---|---|
| `wss://…/agent/v1/relay/control` | machine | always; redial 1 s doubling to 1 min | Cloud → machine: `{"open":"s_…"}`. Pings every 30 s |
| `wss://…/agent/v1/relay/stream/s_…` (warden side) | warden, per SSH dial | one SSH connection | base64 SSH bytes |
| `wss://…/agent/v1/relay/stream/s_…` (machine side) | machine, on `open` | same | base64 SSH bytes, piped to sshd (phase 1) or the built-in server (phase 2) |

Cloud pairs the two stream sockets by id (a room each) and forwards frames
unread. Stream ids: random, one use, 30 s to pair, bound to the warden and
machine that the handshake tokens prove.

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
| T1 | Hacked Cloud sends commands | It has no warden private key: SSH auth fails. It can only drop or delay streams (availability) |
| T2 | Hacked Cloud reads traffic | SSH encryption end to end; Cloud sees ciphertext |
| T3 | Replay of captured frames | SSH session keys are per connection; a replayed stream fails the key exchange. Stream ids are one use |
| T4 | Denied / malformed input | Handshake without valid token → 401. Unknown stream id, second pairing, frame >1 MB, non-base64 → close. Machine accepts only `open` messages on control, nothing else |
| T5 | Stolen machine token | Opens a socket as that machine only; can't authenticate to the warden (warden pins the machine's host key). Rotate by `join` again |
| T6 | Stale token / removed machine | Remove in Cloud: token hash deleted, open sockets closed, next dial 401. Machine stops and says to `join` again |
| T7 | Hacked Cloud **at enrolment** swaps keys | D8: the user confirms on the machine the short code the warden shows; a swapped key gives a different code and `join` stops. `join --warden-key SHA256:…` for unattended installs |
| T8 | Warden key leaked | Rotate on the warden; it pushes the new key to each machine over SSH (old key signs the change), then revokes the old one. Machines not reachable keep the old key until reached: list them |
| T9 | Resource exhaustion | Per-machine cap on open streams (e.g. 16), 30 s pairing deadline, idle stream timeout, throttle on `join` |
| T10 | Passkey step bypass | "Add machine" needs a fresh passkey sign-in (D9) |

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

## Open questions

| # | Question |
|---|---|
| Q1 | D5 (SSH over the relay) and D6 (one socket per SSH connection) are still proposals: confirm before the build |
| Q2 | Can account.orimovo.co.uk prove a fresh passkey to Cloud (OIDC `amr`, `max_age`)? D9 needs it; check during the build |
| Q3 | Phase 2 built-in SSH server: which account runs commands on Windows (SYSTEM or an admin user) and on the Mac (tart user)? |
