package npln

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authpb "github.com/openpak/npln/proto/auth/v1"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
)

func makeFakeNSAToken(openpakClaim, titleID, appVer string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(map[string]any{
		"openpak": openpakClaim,
		"nintendo": map[string]any{
			"ai": titleID,
			"av": appVer,
		},
	})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestSplatoon3V12AppVersionGateAndXPowerDuoDefaults(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "test-internal-key")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/switch/identity":
			_ = json.NewEncoder(w).Encode(Account{
				PID:        4242,
				BaasUserID: "baas-v12-player",
				Nickname:   "Inkling",
				Country:    "US",
			})
		case "/internal/title-version":
			ver := r.URL.Query().Get("version")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"latest":          "002c0000",
				"update_required": ver != "002c0000",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("NX_INTERNAL_URL", srv.URL)

	// Outdated v11.3.0 (002a0000) token is refused with FAILED_PRECONDITION (2321-3072).
	oldTok := &authpb.ExternalIdToken{Token: &authpb.ExternalIdToken_NsaIdToken{NsaIdToken: makeFakeNSAToken("op-claim", AppID, "002a0000")}}
	if _, _, err := gatedIdentity(oldTok, Tenant); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("outdated v11.3.0 gatedIdentity err=%v, want FailedPrecondition", err)
	}

	// Current v12.0.1 (002c0000) token succeeds.
	curTok := &authpb.ExternalIdToken{Token: &authpb.ExternalIdToken_NsaIdToken{NsaIdToken: makeFakeNSAToken("op-claim", AppID, "002c0000")}}
	pid, userPath, err := gatedIdentity(curTok, Tenant)
	if err != nil || pid != 4242 {
		t.Fatalf("v12.0.1 gatedIdentity failed: pid=%d user=%q err=%v", pid, userPath, err)
	}

	// XPowerArea initialization populates v12.0.0 solo/pair X Battle counters & decay history.
	ugc := newUGCStore(t.TempDir() + "/ugc.json")
	gr := newGameRecord(ugc)
	ctx := bearerCtx(pid, lastSeg(userPath))
	resp, err := gr.InitializeAttributes(ctx, &toyohrpb.InitializeAttributesRequest{
		User:           userPath,
		InitializeType: "XPowerArea",
		XPowerArea:     &toyohrpb.InitializeAttributesRequest_XPowerArea{},
	})
	if err != nil {
		t.Fatalf("InitializeAttributes(XPowerArea): %v", err)
	}
	f := resp.GetAttributes().GetFields()
	for _, k := range []string{
		"battle_count_solo_x_ar",
		"battle_count_pair_x_ar",
		"total_count_solo_win_x_ar",
		"total_count_solo_lose_x_ar",
		"total_count_pair_win_x_ar",
		"total_count_pair_lose_x_ar",
	} {
		if f[k] == nil {
			t.Fatalf("missing v12 X Battle duo integer field %q", k)
		}
	}
	if f["pair_decay_rate_history_x_ar"].GetArrayValue() == nil {
		t.Fatalf("missing v12 pair_decay_rate_history_x_ar array value")
	}
}
