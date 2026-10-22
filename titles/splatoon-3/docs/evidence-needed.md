# Evidence needed

> **Current Switch client (2026-10-13): Harbor**, at
> `~/REPOS/Openpak/emulators/harbor`. Harbor is an independent
> OpenPak project based on Eden. Citron, Ryujinx (desktop and Android), and
> the former OpenPak Eden checkouts have been removed. References to those
> forks below record historical evidence only: do not run their commands,
> reinstall them, or select them for current work. Use Harbor's README and
> current handoff for builds and testing; old results do not establish Harbor parity.

Rewritten after the clean-room policy changed to allow reading the earlier implementation for
facts. Most of what this file used to ask for is now answered in
[`provenance.md`](provenance.md) and did not need a capture after all. What is left is the part no
document can supply: whether OpenPak's own stack satisfies this client.

Before touching an emulator, read
[`emulator-launch-protocol.md`](https://github.com/openpak/docs/blob/main/playbooks/emulator-launch-protocol.md) — one instance
per data dir, the game path on the cmdline is the only title identifier, and **ask first** if
another title is running. Raw logs, dumps and captures stay outside this repository.

## 1. The certificate-acceptance patch, for the current build

**Blocks everything else.** Without it the client completes TLS and abandons its own call before
sending a HEADERS frame, and no server-side work is observable.

The SDK reads a never-set "certificate accepted" byte and selects an always-OK verify callback when
it is set. An offset exists for an older Splatoon 3 build (`LDRB W10,[X21,#0x38]`, S3-main
`0x157B20`); **all patch work is scoped to one exact build id**, so it must be re-derived for the
build actually installed. Dump the active-update `main` NSO, convert with `ELF converter tool`, confirm
by control-flow shape and original bytes, record the build id beside the offset.

Address mapping: ELF VA is 0-based; flat-NSO / Ryujinx IPS offset = VA + `0x100`; citron
`nso.cpp` offset = VA; Ghidra address = VA + `0x100000`.

**Decision rule.** Patch on/off is the differential — run both. With it on, the client must emit
its HTTP/2 preface *and* a HEADERS frame.

## 2. First contact against our auth

**Answers:** whether nx-baas's identity projection is one this client accepts.

Run `cmd/npln` with a certificate covering the tenant host, point the game at it, boot once.

```sh
go build -o /tmp/s3-npln ./cmd/npln
CERT_FILE=… KEY_FILE=… NPLN_LISTEN=127.0.0.1:21012 HEALTH_LISTEN=127.0.0.1:21013 \
  NX_INTERNAL_URL=http://127.0.0.1:20070 NX_INTERNAL_KEY=… NPLN_JWT_KEY=/persistent/path \
  /tmp/s3-npln
```

Redirect, one variable at a time:

- **Ryujinx (preferred).** A line for
  `t-dce9377b-lp1.lp1.t.npln.srv.nintendo.net` in the console's
  `atmosphere/hosts/default.txt`, which Ryujinx writes and `DnsMitmResolver` reads; `dns.mitm`
  picks the file up at boot only, so restart after changing it. (The `openpak_routes.env` route
  table this step used to name was retired with the launch wrappers on 2026-09-26.)
- **citron.** `OPENPAK_S3_DEBUG_PROXY_IP=127.0.0.1` (its DNS hook matches any host containing
  `npln`) and `OPENPAK_S3_DEBUG_PROXY_PORT=21012`. Pin the same values in `qt-config.ini` — a
  fresh citron profile silently prefers the production IPs over the environment.

**Decision rule.** `[Auth] IssuePrearrangedUserToken pid=…` means the identity chain works end to
end. `identity not provable` → check, in order, that the id_token's `openpak` claim was minted by the
*same* nx-baas, that `NX_INTERNAL_KEY` matches, and that the persona is linked. `[CONN] begin` with
zero RPCs → go back to item 1. No `[TLS] ClientHello` → the redirect did not take.

**Record:** the ordered `UNIMPLEMENTED` method list. That is the real work queue for this
repository, in the order the game wants it.

## 3. The friendless player

**Answers:** whether OpenPak's friends service is safe for an account with no friends.

An empty `SubscribeFriendUsers` response has been measured aborting the game's plaza resource-path
parser (`2162-0001`). A working server dodges it by falling back to recorded bytes; we have none,
and inventing a friend would be worse than the crash. So this is the first thing to run once
item 2 produces RPCs, and it is cheap: boot with a persona that has no friends, then with two
personas that are friends with each other, and compare.

**Decision rule.** If the friendless account aborts in the plaza and the friended one does not,
the empty response is confirmed as the cause and OpenPak needs an answer — most likely a
minimal self-referential friend entry, which is a design decision, not a guess to make here.
Record which it was.

## 4. The nx-baas REST bootstrap, on hardware

**Answers:** whether the four defects in `design.md` are the only ones.

The pre-gRPC Vermillion/Penne chain is nx-baas's, it is currently wrong for this title in four
identified ways, and it is console-facing — so this is a scoped nx-baas change validated against
hardware, not a change to make blind. The console link works today and must keep working.

**Decision rule.** Fix one endpoint, re-link a console, confirm the link still works, then boot
Splatoon 3 and see how much further it gets. The failure signatures are distinctive: an endless
bootstrap loop that never reaches the tenant points at the device id or the `vphyms` 404; reaching
the lobby and stopping there with `2321-4992` points at `online_license`.

## 5. Stage and rule ids

**Answers:** the one assumption in the generated rotation.

`cmd/genrotation` emits rule ids 0–4 and stage ids 1..N. The rule ordering follows public SplatNet 3
naming; that the tenant's ids match that numbering is unverified. Both are flags, so a capture
corrects them without a code change.

**Decision rule.** Boot to the lobby with a generated rotation. If the rotation appears but names
the wrong stages, the ids are off and the numbering needs establishing — cheap. If the game aborts
(`2162-0001`) rather than showing a wrong stage, the ids are load-bearing in a way this repository
assumed they were not, and that assumption goes in `provenance.md` as measured.

## 6. Schedules: the real rotation

**Answers:** the largest unbudgeted piece of the title.

**Answers:** whether a *generated* rotation is enough, or whether the game wants a real one.

Decided and built: the server generates. What is untested is whether the game accepts a synthetic
rotation at all — the shapes are right and the set is internally consistent, but no console has
seen one.

**Decision rule.** The acceptance test is: the game shows a current rotation in
the lobby instead of reporting that stage information is unavailable. Note that inconsistent
timestamps across a schedule set are not rejected but *crash* the game (`2162-0001`), so this needs
a real test rather than eyeballing.

## 7. The session endpoint's certificate name

**Answers:** the last unknown in the session path.

The console dials the session endpoint directly and presents a hostname of its own for it. Two
candidates appear in the record, and a single-label wildcard covers neither multi-label name
automatically. `cmd/npln` already logs every ClientHello's SNI, so pointing the session listener at
it and reading one line settles it — do that before issuing any certificate for `22210`.

## 8. Two clients in a match

Matchmaking, the game-session service and the gamesync mailbox now exist (as does friends/presence),
so this is the first end-to-end target once 1–7 pass. A regular battle needs **eight** players — the
game checks the roster itself and refuses below the mode's size — so a two-client test can validate
the matchmaking call sequence (`CreateMatchmakingTicket` → `TrackMatchmakingTicket` →
`AllocateIceServerSet` on `GameSessionService`) and the gamesync mailbox, but it cannot start a real
battle. A Private Battle (two consoles, one room) is the first two-console target. Plan for
that rather than reading the roster refusal as a bug.

**Decision rule.** With the matchmaking pool lowered, `CreateMatchmakingTicket` must reach
`SUCCEEDED` with a `game_session`; the client then opens a second connection to `GameSession.Host:Port`
(the `:22210` session listener) and drives `Gamesync/IssueToken` → `KeepUserSession`. If the host
parks on a connecting screen, the seeded `SessionInfo` document's name or fields are wrong (§5,
design.md) — the `[gamesync] watch target … -> N existing document(s)` log line says whether the host
is watching the document we seeded. If it crashes at ~72 s (`2162-0001`), a pushed document has an
empty or untyped field.

---

## Not needed

- A capture to establish the tenant, the token claim shape, the call order, or the error codes.
  Those are settled — see `provenance.md`.
- SplatNet 3 (`api.lp1.av5ja.srv.nintendo.net`). The smartphone-app GraphQL surface, publicly
  documented by `s3s`/`imink`, not on the tenant, and not needed to reach a match.
