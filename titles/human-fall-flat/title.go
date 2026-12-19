// Package humanfallflat is Human: Fall Flat (01000CA004DCA000) on the shared NPLN host.
//
// Verified against Switch v1.6.4 (content version 1769472 / 0x001b0000): upgraded from
// v1.6.1's NPLN 1.41.1 + Pia 6.42.0 to NPLN 1.43.3 + Pia 6.42.1 (PiaUnityCore 2.14.0,
// nnSdk 20.5.15, Unity 6000.0.50f1). SWPiaUnity.TryInitializeNpln passes application ID
// "t-5cbc0f31" (tenants/t-5cbc0f31-lp1) and communication version 1; MakeCreateSessionSetting
// uses MainMatchmakingConfig (max 8 players, region=1, UTF-8 AppData JSON in _Pia_SystemData)
// and MakeSessionSearchCriteria uses MainGameSessionSearchConfig (region=1, list size 25).
// No third-party backend is active on Switch (GiftService/hff.terahard.org is legacy PC code
// with no initialization callers; BCAT is disabled). Switch 2 exclusive extra levels
// (LevelType=1, LevelID>=13) are filtered client-side by CheckForIncompatibleLobbies.
package humanfallflat

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Switch application id.
const TitleID = "01000CA004DCA000"

// DefaultTenant is Human: Fall Flat's NPLN tenant (SWPiaUnity.TryInitializeNpln "t-5cbc0f31").
const DefaultTenant = "tenants/t-5cbc0f31-lp1"

// Title is this game's entry in the shared NPLN host: tenant port 21124, session 22240
// (ports.md). Lobbies hold up to 8 players (MainMatchmakingConfig) and emit per-title
// Rewards metrics (hosted sessions, 4+ player squads, 8-player full houses, and distinct
// levels played online) alongside game_sessions.human-fall-flat.
var Title = stardewset.Title("human-fall-flat", TitleID, ":21124", ":21125", ":22240", DefaultTenant, npln.Options{
	DefaultMaxParticipants: 8,
	OnSessionTick:          newRewardsTracker().tick,
})
