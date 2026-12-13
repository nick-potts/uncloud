package network

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestNextEndpoint(t *testing.T) {
	a := netip.MustParseAddrPort("192.0.2.1:51820")
	b := netip.MustParseAddrPort("192.0.2.2:51820")
	c := netip.MustParseAddrPort("198.51.100.3:51820")
	now := time.Now()
	for _, tc := range []struct {
		name                   string
		triedAgo, handshakeAgo int // seconds
		current                netip.AddrPort
		advertised             []netip.AddrPort
		want                   netip.AddrPort
	}{
		{"no endpoints", 0, 0, a, nil, netip.AddrPort{}},
		{"one endpoint", 20, 300, a, []netip.AddrPort{a}, netip.AddrPort{}},
		{"no endpoint yet", 20, 300, netip.AddrPort{}, []netip.AddrPort{a, b}, a},
		{"waiting for first handshake", 14, 300, a, []netip.AddrPort{a, b}, netip.AddrPort{}},
		{"retry silent peer", 15, 300, a, []netip.AddrPort{a, b}, b},
		{"ignore handshake from before change", 16, 20, a, []netip.AddrPort{a, b}, b},
		{"established", 600, 274, b, []netip.AddrPort{a, b}, netip.AddrPort{}},
		{"stale", 600, 275, b, []netip.AddrPort{a, b}, a},
		{"healthy reverse path", 600, 12, c, []netip.AddrPort{a, b}, netip.AddrPort{}},
		{"stale reverse path", 600, 360, c, []netip.AddrPort{a, b}, a},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := peer{endpoints: tc.advertised, triedAt: now.Add(-time.Duration(tc.triedAgo) * time.Second)}
			dev := wgtypes.Peer{LastHandshakeTime: now.Add(-time.Duration(tc.handshakeAgo) * time.Second)}
			if tc.current.IsValid() {
				dev.Endpoint = net.UDPAddrFromAddrPort(tc.current)
			}
			require.Equal(t, tc.want, p.nextEndpoint(dev, now))
		})
	}
}
