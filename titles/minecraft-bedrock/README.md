# Minecraft (Bedrock) — NPLN tenant

Switch application `0100D71004694000` (`Minecraft`, Bedrock Edition, verified on `v1.26.71` / `v10878976`).

| Setting | Value |
| --- | --- |
| `NPLN_TITLE` | `minecraft-bedrock` |
| Tenant | `tenants/t-b4c1082f-lp1` (`t-b4c1082f-lp1.lp1.t.npln.srv.nintendo.net`) |
| `NPLN_LISTEN` | `:21132` |
| `HEALTH_LISTEN` | `:21133` |
| `NPLN_SESSION_LISTEN` | `:24580` |
| Rewards metric | `game_sessions.minecraft` |

## What it serves

Serves `nn.npln.auth.v1.Auth`, `nn.npln.friends.v1.Friends`, `nn.npln.friends.v1.PresenceService`, `nn.npln.matchmaking.v1.GameSessionService`, and `nn.npln.gamesync.v1.Gamesync` for Switch-native multiplayer discovery, session documents, and friend presence alongside `openpak/playfab`, `openpak/xbl`, and `openpak/minecraft-bedrock`.
