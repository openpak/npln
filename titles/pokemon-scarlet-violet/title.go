// Package scarletviolet serves both Pokémon editions on one NPLN tenant.
package scarletviolet

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is Scarlet's application ID. Both editions share one tenant.
const TitleID = "0100A3D008C5C000"

// Title is this game's entry in the shared NPLN host: tenant port 21102, session 22260
// (ports.md).
var Title = stardewset.Title("pokemon-scarlet-violet", TitleID, ":21102", ":21103", ":22260", "tenants/t-50e39f8f-lp1", npln.Options{
	AlternateAppID:   "01008f6008c5e000",
	Matchmaker:       true, // Link Battle starts with CreateMatchmakingTicket.
	CallerFirst:      true, // These clients use the first matched user session for GameSync.
	UnionCircle:      true,
	ConfigProperties: true, // Report the requested matchmaking config in GameSync.
	UGC:              true, // Violet reads a player document immediately after IssueToken.
})
