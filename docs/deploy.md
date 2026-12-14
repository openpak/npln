# Deploy: npln

## Image and ports

The image is `ghcr.io/openpak/npln`, built from the multi-stage `Dockerfile` (`go build ./cmd/nplnd`,
Alpine 3.20 runtime) and run as uid 65532. Tenant listeners are on ports >= 20000, so no capability is
needed to bind. Health is a plain `/health` on each title's health port.

| Title | `NPLN_TITLE` | Tenant port | Health port | Session port |
| --- | --- | --- | --- | --- |
| stardew-valley | `stardew-valley` | 21010 | 21011 | — |
| splatoon-3 | `splatoon-3` | 21012 | 21013 | 22210 |
| super-mario-bros-wonder | `super-mario-bros-wonder` | 21014 | 21015 | 22220 |
| super-mario-party-jamboree | `super-mario-party-jamboree` | 21100 | 21101 | 22250 |
| pokemon-scarlet-violet | `pokemon-scarlet-violet` | 21102 | 21103 | 22260 |
| pokemon-legends-arceus | `pokemon-legends-arceus` | 21104 | 21105 | 22270 |
| monster-hunter-rise | `monster-hunter-rise` | 21106 | 21107 | 22280 |
| bayonetta-3 | `bayonetta-3` | 21110 | 21111 | 22290 |
| endless-ocean-luminous | `endless-ocean-luminous` | 21112 | 21113 | 24500 |
| metal-gear-solid-peace-walker | `metal-gear-solid-peace-walker` | 21114 | 21115 | 24530 |
| terraria | `terraria` | 21116 | 21117 | 24540 |
| hamster-playground | `hamster-playground` | 21118 | 21119 | 24510 |
| wavecade | `wavecade` | 21120 | 21121 | 24520 |
| dinkum | `dinkum` | 21122 | 21123 | 22230 |
| human-fall-flat | `human-fall-flat` | 21124 | 21125 | 22240 |
| go-go-town | `go-go-town` | 21126 | 21127 | 24550 |
| plateup | `plateup` | 21128 | 21129 | 24560 |
| core-keeper | `core-keeper` | 21130 | 21131 | 24570 |

## Connectivity

Set `NPLN_CONNECTIVITY_URL` and `NPLN_CONNECTIVITY_TOKEN_FILE` (private 0600 mounted
file) to enable it. With integration configured, allocation failures return gRPC
Unavailable; there is no silent fallback to locally minted credentials. When both
settings are absent, the legacy `NPLN_TURN_SECRET` path remains available for local
development and rollback. Existing TURN allocations retain their normal lifetime.

## Federation routing

Federation routing: set `OPENPAK_ROUTING_URL` (account core, e.g. `http://openpak-account:8000`)
and `OPENPAK_ROUTING_KEY` to read the core's routing table (`internal/routing`, a copy of the
account core's resolver). Every member of a session then gets the STUN/TURN of the session
**host's** region node (host country from the adapter identity, test-node access from the core's
allow-list); with the connectivity service configured, it is sent the host's country instead.
Splatoon 3's latency candidates whose GCP region has a STUN node measure that node. With the URL
unset, or no nodes, everything is answered from home as before. `OPENPAK_REGIONS_URL` is gone.

## cmd/nplnd

- `cmd/nplnd` owns what every title needs identically: the TLS listener on the tenant port
  (`NPLN_LISTEN`, `CERT_FILE`, `KEY_FILE`), the plain `/health` (`HEALTH_LISTEN`) and the
  `NPLN_TURN_SECRET` check. Each title's `NewServer` returns the gRPC server shared by the tenant and session listeners.

## UGC store

Pokémon Scarlet and Violet use the UGC store for player documents. With
`NPLN_DATABASE_URL` configured, the store persists documents in PostgreSQL.
For file storage, point `NPLN_UGC_FILE` at a writable persistent volume. The
default is `ugcstore.json` in the working directory.

## Account erasure

`DELETE /internal/accounts/{account_id}/data` on each title container's health listener
(`HEALTH_LISTEN`, container network only, e.g. `http://openpak-npln-splatoon-3:21013`) with
`Authorization: Bearer $ACCOUNT_ERASE_KEY`. Unset key: 503. The container needs `ACCOUNT_ERASE_KEY`,
`ACCOUNT_INTERNAL_KEY` and optionally `ACCOUNT_GRPC_ADDR` (default `openpak-account:20001`). The NPLN
user ids come from the account's core `switch` links, so call it while the links still exist.
Each container erases its own title's rows and live memory: call every nplnd container.
Erased: cloud save, fest entries, user documents, owned UGC and short codes, Hydro contents, mailboxes,
matchmaking tickets, session membership, counted reward sessions. Kept: Splatoon 3 documents outside
`users/<uid>/` (no owner recorded). Tickets/rooms of other players are untouched.

## Run

```sh
NPLN_TITLE=stardew-valley NPLN_TURN_SECRET=… CERT_FILE=… KEY_FILE=… go run ./cmd/nplnd
```

Every environment variable a title read before is unchanged; `NPLN_TITLE` is the only new one.
The former `stardew-valley` and `splatoon-3` repositories are archived; their history is merged
here.

## Graceful shutdown

Send `SIGTERM` or `SIGINT` and allow at least 10 seconds before a forced stop.
The process drains the tenant, session and health listeners for up to six seconds.
Connections still open at the deadline are closed. A normal stop exits with
status zero. Check the logs for interrupted requests before retrying a write.
