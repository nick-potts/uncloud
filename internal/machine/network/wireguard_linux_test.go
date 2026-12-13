package network

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreferredEndpoints(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:51820")
	second := netip.MustParseAddrPort("192.0.2.2:51820")
	p := newPeer(PeerConfig{AllEndpoints: []netip.AddrPort{first, second}, Endpoint: second}, nil)
	n := WireGuardNetwork{peers: map[string]*peer{"abcd": p}}
	require.Equal(t, map[string]netip.AddrPort{"abcd": second}, n.PreferredEndpoints())

	p.config.AllEndpoints = []netip.AddrPort{second, first}
	require.Empty(t, n.PreferredEndpoints())
	p.config.AllEndpoints = []netip.AddrPort{first}
	require.Empty(t, n.PreferredEndpoints())
	delete(n.peers, "abcd")
	require.Empty(t, n.PreferredEndpoints())
}
