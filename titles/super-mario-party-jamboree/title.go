// Package jamboree is Super Mario Party Jamboree (0100965017338000) on the shared NPLN host.
//
// Tenant t-adf89f68-lp1 from Kinnay's NintendoClients wiki, "NPLN Servers" (PRD Wave 3). Deployed
// 2026-09-18 on Stardew's service set with everything Dinkum taught (switch-nex/npln notes),
// UGC enabled because v2.4.0 reads a document immediately after IssueToken, and ConfigProperties
// enabled so sessions carry _BaseConfigName / _AliasSuffix and Gamesync mcn serves Jamboree's
// own config name.
package jamboree

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Switch application id.
const TitleID = "0100965017338000"

// Title is this game's entry in the shared NPLN host: tenant port 21100, session 22250
// (ports.md).
var Title = stardewset.Title("super-mario-party-jamboree", TitleID, ":21100", ":21101", ":22250", "tenants/t-adf89f68-lp1", npln.Options{
	ConfigProperties: true,
	UGC:              true,
	UploadRelay:      "jamboree",
})
