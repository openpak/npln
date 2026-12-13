# Local NPLN TURN validation

Run `GOWORK=off go test -race -count=3 .` here with the connectivity
checkout at the workspace location in go.mod. The separate module keeps
Pion out of the service binary. Use a connectivity revision with the ICE API.

The real NPLN adapter registers a synthetic identity and obtains short-lived
credentials over HTTP. A loopback Pion server checks the TURN REST password.
The client performs STUN binding and TURN allocation, sends a datagram through
the allocation and verifies the peer reply and both source addresses.

This tests the TURN data path independently of game ICE candidate selection.
Regional coturn deployments and retail gameplay require separate validation.
