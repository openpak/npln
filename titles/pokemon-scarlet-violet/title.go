// Package scarletviolet is Pokémon Scarlet and Violet (0100A3D008C5C000) on the shared NPLN host.
//
// Tenant t-50e39f8f-lp1 from Kinnay's NintendoClients wiki, "NPLN Servers" (PRD Wave 3). Deployed
// 2026-09-18 on Stardew's service set with everything Dinkum taught (switch-nex/npln notes),
// before any boot: its first run's log is the list of what it needs beyond that set.
package scarletviolet

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is Scarlet's application ID. Both editions share one tenant.
const TitleID = "0100A3D008C5C000"

// Title is this game's entry in the shared NPLN host: tenant port 21102, session 22260
// (ports.md).
var Title = stardewset.Title("pokemon-scarlet-violet", TitleID, ":21102", ":21103", ":22260", "tenants/t-50e39f8f-lp1", npln.Options{AlternateAppID: "01008f6008c5e000"})
