// Run separately from the service build. All listeners and allocations are loopback-only.
package turnlab

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	shared "github.com/openpak/connectivity"
	"github.com/openpak/npln/internal/connectivity"
	"github.com/pion/turn/v4"
)

func TestTURNDataPath(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	socket := func() net.PacketConn {
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		check(err)
		t.Cleanup(func() { c.Close() })
		return c
	}
	listener := socket()
	address := listener.LocalAddr().String()
	secret, token := strings.Repeat("s", 32), strings.Repeat("t", 32)
	server, err := turn.NewServer(turn.ServerConfig{Realm: "lab", AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil),
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: listener, RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"}}}})
	check(err)
	defer server.Close()
	svc, err := shared.New(shared.Config{BackendTokens: map[string]string{"npln": token}, AllowPrivateEndpoints: true, Resources: []shared.Resource{{ID: "lab", Home: true, Healthy: true, STUN: address, TURN: address, TURNSecret: secret}}})
	check(err)
	defer svc.Close()
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()
	api, err := connectivity.New(ts.URL, token)
	check(err)
	ice, err := api.Allocate(context.Background(), connectivity.Identity{Title: "lab", Session: "ice", Player: "one", Generation: "first", Component: "udp"}, "", 120)
	check(err)
	client, err := turn.NewClient(&turn.ClientConfig{STUNServerAddr: ice.STUN, TURNServerAddr: ice.TURN, Conn: socket(), Username: ice.Username, Password: ice.Password})
	check(err)
	defer client.Close()
	check(client.Listen())
	_, err = client.SendBindingRequest()
	check(err)
	relay, err := client.Allocate()
	check(err)
	defer relay.Close()
	peer := socket()
	for _, p := range [][2]net.PacketConn{{relay, peer}, {peer, relay}} {
		_, err = p[0].WriteTo([]byte("lab"), p[1].LocalAddr())
		check(err)
		check(p[1].SetReadDeadline(time.Now().Add(2 * time.Second)))
		buf := make([]byte, 64)
		n, from, err := p[1].ReadFrom(buf)
		check(err)
		if string(buf[:n]) != "lab" || from.String() != p[0].LocalAddr().String() {
			t.Fatal("wrong payload or source")
		}
	}
}
