package npln

import (
	"context"
	"fmt"
	"strings"

	emit "github.com/openpak/rewards-emit"

	commonpb "github.com/openpak/npln/proto/common"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

// resolveBaasForUID resolves an NPLN user id ("u-...") to its 16-hex Switch BAAS user id.
func resolveBaasForUID(uid string) string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return ""
	}
	userDir.Lock()
	baas := userDir.byUID[uid].BaasUserID
	userDir.Unlock()
	if baas != "" {
		return baas
	}
	return stardew.BaasOf(uid)
}

// resolveBaasFromCtx returns the caller's Switch BAAS user id from in-memory identity state
// or the account lookup cache.
func resolveBaasFromCtx(ctx context.Context) string {
	if uid := callerUID(ctx); uid != "" {
		if baas := resolveBaasForUID(uid); baas != "" {
			return baas
		}
	}
	if acc, ok := callerAccount(ctx); ok && acc != nil {
		return acc.BaasUserID
	}
	return ""
}

func emitS3Reward(rewards *emit.Client, id, metric, baas string) {
	if rewards == nil || id == "" || metric == "" || baas == "" {
		return
	}
	rewards.Event(emit.Event{
		ID:     id,
		Metric: metric,
		Player: &emit.Identity{Namespace: "switch", Subject: baas},
		Delta:  1,
	})
}

func isCoopVerdict(fields map[string]*commonpb.Value) bool {
	if fields == nil {
		return false
	}
	if strings.TrimSpace(fields["coop_mode"].GetStringValue()) != "" {
		return true
	}
	if strings.TrimSpace(fields["shift_id"].GetStringValue()) != "" {
		return true
	}
	if _, ok := fields["golden_ikura_num"]; ok {
		return true
	}
	return false
}

// recordBattleVerdictRewards emits per-battle (splatoon3_battles) or per-shift
// (splatoon3_coop_shifts) Rewards events for every resolved player in a referee verdict.
func recordBattleVerdictRewards(requestID string, verdict *commonpb.MapValue, rewards *emit.Client, resolveBaas func(string) string) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || verdict == nil || rewards == nil {
		return
	}
	fields := verdict.GetFields()
	players := collectVerdictUIDs(fields)
	if len(players) == 0 {
		return
	}
	metric := "splatoon3_battles"
	prefix := "s3:battle:"
	if isCoopVerdict(fields) {
		metric = "splatoon3_coop_shifts"
		prefix = "s3:coop:"
	}
	if resolveBaas == nil {
		resolveBaas = resolveBaasForUID
	}
	seen := map[string]bool{}
	for _, uid := range players {
		baas := strings.TrimSpace(resolveBaas(uid))
		if baas == "" || seen[baas] {
			continue
		}
		seen[baas] = true
		emitS3Reward(rewards, fmt.Sprintf("%s%s:%s", prefix, baas, requestID), metric, baas)
	}
}
