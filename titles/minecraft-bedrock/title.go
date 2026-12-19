// Package minecraftbedrock is Minecraft (Bedrock, 0100D71004694000) on the shared NPLN host.
//
// Switch update v1.26.71 (v10878976, SDK 22.2.11.0, NintendoSDK_NPLN 1.51.0)
// dials tenant t-b4c1082f-lp1.lp1.t.npln.srv.nintendo.net at startup for
// Nintendo platform auth, friends/presence, GameSessionService, and Gamesync.
package minecraftbedrock

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Nintendo Switch application ID for Minecraft (Bedrock).
const TitleID = "0100D71004694000"

// DefaultTenant was verified statically in main.ro and observed live in Harbor on 2026-12-19.
const DefaultTenant = "tenants/t-b4c1082f-lp1"

// Title serves tenant 21132, health 21133 and session/Gamesync 24580.
// Preserves the game's session config names and reports online co-op sessions
// to OpenPak Rewards under game_sessions.minecraft.
var Title = stardewset.Title("minecraft-bedrock", TitleID, ":21132", ":21133", ":24580", DefaultTenant,
	npln.Options{
		ConfigProperties:       true,
		DefaultMaxParticipants: 8,
		RewardsMetric:          "game_sessions.minecraft",
	})
