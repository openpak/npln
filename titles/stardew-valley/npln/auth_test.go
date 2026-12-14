package npln

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/openpak/npln/bans"
	authpb "github.com/openpak/npln/proto/auth/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

// A re-issue without a provable token passes only for the user this same connection proved.
func TestIssueTokenTrustsOnlyItsOwnConnection(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"pid":1800000005,"baas_user_id":"9198f6a6930b5fd1","nickname":"Host"}`)
	}))
	defer adapter.Close()
	oldURL := adapterURL
	adapterURL = adapter.URL
	defer func() { adapterURL = oldURL }()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, "", AppID)
	go srv.Serve(lis)
	defer srv.Stop()
	dial := func() authpb.AuthClient {
		c, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return authpb.NewAuthClient(c)
	}
	ctx := context.Background()
	jwt := "eyJhbGciOiJSUzI1NiJ9." + b64u([]byte(`{"openpak":"nx2.a.b"}`)) + ".sig"
	garbage := &authpb.ExternalIdToken{Token: &authpb.ExternalIdToken_NsaIdToken{NsaIdToken: "00000000000000010000000000000000"}}

	host := dial()
	first, err := host.IssuePrearrangedUserToken(ctx, &authpb.IssuePrearrangedUserTokenRequest{
		ExternalIdToken: &authpb.ExternalIdToken{Token: &authpb.ExternalIdToken_NsaIdToken{NsaIdToken: jwt}}})
	if err != nil {
		t.Fatal(err)
	}
	me := first.GetUser().GetName()

	if _, err := host.IssueToken(ctx, &authpb.IssueTokenRequest{User: me, ExternalIdToken: garbage}); err != nil {
		t.Fatalf("same connection, same user: %v", err)
	}
	if _, err := host.IssueToken(ctx, &authpb.IssueTokenRequest{User: me + "x", ExternalIdToken: garbage}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("same connection, other user: %v", err)
	}
	if _, err := dial().IssueToken(ctx, &authpb.IssueTokenRequest{User: me, ExternalIdToken: garbage}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("new connection: %v", err)
	}

	// a connection that only ever showed our access token (a console reconnecting after a
	// server restart) has proven the user too
	back := dial()
	bctx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+first.GetToken().GetAccessToken())
	if _, err := back.ValidateToken(bctx, &emptypb.Empty{}); err != nil {
		t.Fatal(err)
	}
	if _, err := back.IssueToken(ctx, &authpb.IssueTokenRequest{User: me, ExternalIdToken: garbage}); err != nil {
		t.Fatalf("reconnected with a bearer: %v", err)
	}
}

func TestCreateUserForSharedTitles(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/test.pem")
	t.Setenv("NX_INTERNAL_KEY", "test")
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/switch/identity" || r.Header.Get("X-Internal-Key") != "test" {
			t.Error("wrong adapter request")
			w.WriteHeader(400)
			return
		}
		var input struct {
			OpenPak string
			PID     uint64
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || (input.OpenPak != "fixture" && input.PID != 1800000005) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"pid":1800000005,"baas_user_id":"9198f6a6930b5fd1"}`)
	}))
	defer adapter.Close()

	oldGate := bans.Default
	bans.Default = bans.New(adapter.URL, "test")
	defer func() { bans.Default = oldGate }()
	oldURL, oldTenant, oldOptions := adapterURL, Tenant, titleOptions
	adapterURL = adapter.URL
	defer func() { adapterURL, Tenant, titleOptions = oldURL, oldTenant, oldOptions }()
	for _, game := range []struct{ name, tenant, app string }{
		{"scarlet", "tenants/t-50e39f8f-lp1", "0100a3d008c5c000"},
		{"violet", "tenants/t-50e39f8f-lp1", "01008F6008C5E000"},
		{"jamboree", "tenants/t-adf89f68-lp1", "0100965017338000"},
		{"arceus", "tenants/t-e047112f-lp1", "01001f5010dfa000"},
		{"rise", "tenants/t-e1c218b5-lp1", "0100b04011742000"},
	} {
		t.Run(game.name, func(t *testing.T) {
			t.Setenv("NPLN_UGC_FILE", t.TempDir()+"/ugc.json")
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			primary, opts := game.app, Options{UGC: game.name == "jamboree"}
			if game.name == "scarlet" || game.name == "violet" {
				primary = "0100a3d008c5c000"
				opts.AlternateAppID = "01008f6008c5e000"
				opts.UGC = true
			}
			srv := NewServer(nil, game.tenant, primary, opts)
			go srv.Serve(lis)
			defer srv.Stop()
			conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			c := authpb.NewAuthClient(conn)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			token := func(app, claim string) *authpb.ExternalIdToken {
				payload := fmt.Sprintf(`{"openpak":%q,"nintendo":{"ai":%q}}`, claim, app)
				return &authpb.ExternalIdToken{Token: &authpb.ExternalIdToken_NsaIdToken{NsaIdToken: "header." + b64u([]byte(payload)) + ".sig"}}
			}
			ext := token(game.app, "fixture")
			req := &authpb.CreateUserRequest{Parent: game.tenant, ExternalIdToken: ext}
			want := game.tenant + "/users/" + userID("9198f6a6930b5fd1")
			for range 2 {
				u, err := c.CreateUser(ctx, req)
				if err != nil || u.GetName() != want || u.GetAccount() != "" || u.GetShortId() != 0 {
					t.Fatalf("create: %v %v", u, err)
				}
				req.User = &authpb.User{Name: "foreign", Account: "other", ShortId: 42}
			}
			issued, err := c.IssueToken(ctx, &authpb.IssueTokenRequest{User: want, ExternalIdToken: ext})
			if err != nil || issued.GetToken().GetUser() != want || issued.GetToken().GetAccessToken() == "" {
				t.Fatalf("issue after create: %v", err)
			}
			if opts.AlternateAppID != "" {
				check := func(tok *authpb.Token, err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					ctx := metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok.GetAccessToken()))
					_, _, app, ok := bearerIdentity(ctx)
					if !ok || app != strings.ToLower(game.app) {
						t.Fatalf("issued app %q, want %s", app, game.app)
					}
				}
				check(issued.GetToken(), nil)
				retry, err := c.IssueToken(ctx, &authpb.IssueTokenRequest{User: want})
				check(retry.GetToken(), err)
				refresh := &authpb.RefreshTokenRequest{RefreshToken: issued.GetToken().GetRefreshToken()}
				refreshed, err := c.RefreshToken(ctx, refresh)
				check(refreshed.GetToken(), err)
				signed := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+issued.GetToken().GetAccessToken())
				refreshed, err = c.RefreshToken(signed, &authpb.RefreshTokenRequest{})
				check(refreshed.GetToken(), err)
				wrong := metadata.AppendToOutgoingContext(ctx, "npln-tenant-id", "wrong")
				if _, err = c.RefreshToken(wrong, refresh); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("cross-tenant refresh: %v", err)
				}
				if _, err = c.IssueToken(ctx, &authpb.IssueTokenRequest{User: want, ExternalIdToken: token(AppID, "fixture")}); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("wrong title: %v", err)
				}
				pre, err := c.IssuePrearrangedUserToken(ctx, &authpb.IssuePrearrangedUserTokenRequest{Tenant: game.tenant, ExternalIdToken: ext})
				check(pre.GetToken(), err)
				anon, err := c.IssueAnonymousUserToken(ctx, &authpb.IssueAnonymousUserTokenRequest{Tenant: game.tenant, ExternalIdToken: ext})
				check(anon.GetToken(), err)
				refresh.RefreshToken += "x"
				if _, err = c.RefreshToken(ctx, refresh); status.Code(err) != codes.Unauthenticated {
					t.Fatalf("tampered refresh: %v", err)
				}
			}
			if opts.UGC {
				store := ugcpb.NewUgcstoreClient(conn)
				name := game.tenant + "/documents/players/" + lastSeg(want)
				read := &ugcpb.GetDocumentRequest{Name: name}
				if _, err := store.GetDocument(ctx, read); status.Code(err) != codes.Unauthenticated {
					t.Fatalf("anonymous read: %v", err)
				}
				signed := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+issued.GetToken().GetAccessToken())
				if _, err := store.GetDocument(signed, read); status.Code(err) != codes.NotFound {
					t.Fatalf("first read: %v", err)
				}
				if _, err := store.CommitDocuments(signed, putDoc(name, nil)); err != nil {
					t.Fatal(err)
				}
				if doc, err := store.GetDocument(signed, read); err != nil || doc.GetName() != name {
					t.Fatalf("read after write: %v", err)
				}
			}
			for _, bad := range []*authpb.CreateUserRequest{
				{Parent: game.tenant}, {Parent: StardewTenant, ExternalIdToken: ext},
				{Parent: game.tenant, ExternalIdToken: token(AppID, "fixture")},
				{Parent: game.tenant, ExternalIdToken: token(game.app, "refused")},
			} {
				if _, err := c.CreateUser(ctx, bad); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("expected refusal, got %v", err)
				}
			}
			if _, err := c.CreateUser(metadata.AppendToOutgoingContext(ctx, "npln-tenant-id", "wrong"), req); status.Code(err) != codes.PermissionDenied {
				t.Fatal(err)
			}
			if _, err := c.CreateUser(ctx, &authpb.CreateUserRequest{}); status.Code(err) != codes.InvalidArgument {
				t.Fatal(err)
			}
		})
	}
}
