package network

import (
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type peer struct {
	endpoints []netip.AddrPort
	triedAt   time.Time
}

// Give a new endpoint 15 seconds for its first handshake. After one
// succeeds, allow WireGuard its usual handshake and rekey retry window.
const (
	endpointConnectionTimeout = 15 * time.Second
	peerDownInterval          = (180 + 5 + 90) * time.Second
)

func (p peer) nextEndpoint(live wgtypes.Peer, now time.Time) netip.AddrPort {
	if len(p.endpoints) == 0 {
		return netip.AddrPort{}
	}
	if live.Endpoint == nil {
		return p.endpoints[0]
	}
	if now.Sub(p.triedAt) < endpointConnectionTimeout ||
		(live.LastHandshakeTime.After(p.triedAt) && now.Sub(live.LastHandshakeTime) < peerDownInterval) {
		return netip.AddrPort{}
	}
	// WireGuard may have learned an address via a reverse connection.
	// If it stops working, start again with the first advertised address.
	current := live.Endpoint.AddrPort()
	index := slices.Index(p.endpoints, current)
	next := p.endpoints[(index+1)%len(p.endpoints)]
	if next == current {
		return netip.AddrPort{}
	}
	return next
}
