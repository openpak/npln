// Package stardewset hosts a title on Stardew Valley's verified NPLN service set (auth,
// friends, game sessions, gamesync) under the title's own tenant. It is how a title that
// OpenPak has not yet observed gets on the air: its first boot's UNIMPLEMENTED log is
// the list of what it needs beyond Stardew.
package stardewset

import (
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	emit "github.com/openpak/rewards-emit"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/redact"
	"github.com/openpak/npln/titles/stardew-valley/npln"
)

var tenantShape = regexp.MustCompile(`^tenants/t-[0-9a-f]{8}-lp1$`)

// Title builds a title's host entry. session is the gamesync/session address every
// joiner dials directly (not through Traefik, which only knows SNI); without it a
// session is advertised at the relay default, 127.0.0.1, and nobody can join.
// titleID is the Switch application id, the access token's app_id. defaultTenant may be empty when no source gives the tenant yet: the title then
// refuses to start until NPLN_TENANT is set. opts, at most one, is what the title needs
// different from Stardew (npln.Options).
func Title(name, titleID, listen, healthListen, session, defaultTenant string, opts ...npln.Options) host.Title {
	var routes func(*http.ServeMux)
	if len(opts) > 0 && opts[0].UploadRelay != "" {
		routes = func(m *http.ServeMux) { npln.MountUploads(m, opts[0].UploadRelay) }
	}
	return host.Title{Routes: routes,
		Name:         name,
		Listen:       listen,
		HealthListen: healthListen,
		NewServer: func(creds credentials.TransportCredentials, lis net.Listener) (*grpc.Server, error) {
			tenant, err := Tenant(defaultTenant)
			if err != nil {
				return nil, err
			}
			srv := npln.NewServer(creds, tenant, strings.ToLower(titleID), withRewards(name, opts)...)
			if addr := env("NPLN_SESSION_LISTEN", session); addr != "" && addr != lis.Addr().String() {
				if sl, err := net.Listen("tcp", addr); err != nil {
					log.Printf("session endpoint: cannot listen on %s: %s", addr, redact.Err(err))
				} else {
					log.Printf("session/gamesync endpoint on %s (gRPC/TLS)", addr)
					go func() {
						if err := srv.Serve(sl); err != nil && err != grpc.ErrServerStopped {
							log.Printf("session endpoint: %s", redact.Err(err))
						}
					}()
				}
			}
			return srv, nil
		},
	}
}

// RewardsMetric is the rewards metric a title's online sessions are reported under.
func RewardsMetric(name string) string { return "game_sessions." + name }

// withRewards returns opts with the title's session reporting on: metric game_sessions.<name>,
// sent to the rewards service when REWARDS_EVENTS_URL and REWARDS_EVENTS_KEY are set. A title
// that set its own metric keeps it.
func withRewards(name string, opts []npln.Options) []npln.Options {
	var o npln.Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.RewardsMetric == "" {
		o.RewardsMetric = RewardsMetric(name)
	}
	if o.Rewards == nil {
		o.Rewards = emit.FromEnv("npln-" + name)
	}
	return []npln.Options{o}
}

// Tenant is the tenant to serve: NPLN_TENANT when set (a capture that disagrees with a
// public list wins), else def. A malformed value is refused: the client rejects every
// resource name under a wrong tenant, so serving one is worse than not starting.
func Tenant(def string) (string, error) {
	t := os.Getenv("NPLN_TENANT")
	if t == "" {
		if def == "" {
			return "", errors.New("no known tenant for this title: set NPLN_TENANT=tenants/t-XXXXXXXX-lp1 from the host name its console dials (t-XXXXXXXX-lp1.lp1.t.npln.srv.nintendo.net)")
		}
		return def, nil
	}
	if !tenantShape.MatchString(t) {
		return "", errors.New("NPLN_TENANT must look like tenants/t-XXXXXXXX-lp1, got " + t)
	}
	return t, nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
