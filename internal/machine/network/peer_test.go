package network

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestPeerEndpointRotation(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:51820")
	second := netip.MustParseAddrPort("192.0.2.2:51820")
	cfg := PeerConfig{AllEndpoints: []netip.AddrPort{first, second}, Endpoint: first}
	p := newPeer(cfg, &wgtypes.Peer{Endpoint: net.UDPAddrFromAddrPort(first)})
	p.updateFromDevice(wgtypes.Peer{Endpoint: net.UDPAddrFromAddrPort(first)})
	next, rotate := p.shouldChangeEndpoint()
	require.True(t, rotate)
	require.Equal(t, second, next)

	cfg.Endpoint = next
	p.updateConfig(cfg)
	p.updateFromDevice(wgtypes.Peer{Endpoint: net.UDPAddrFromAddrPort(second)})
	_, rotate = p.shouldChangeEndpoint()
	require.False(t, rotate)

	p.updateFromDevice(wgtypes.Peer{Endpoint: net.UDPAddrFromAddrPort(first), LastHandshakeTime: time.Now()})
	require.Equal(t, first, p.config.Endpoint)
	require.Equal(t, PeerStatusUp, p.status)
}

func TestPeerEndpointSelection(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:51820")
	second := netip.MustParseAddrPort("[2001:db8::1]:51820")
	withdrawn := netip.MustParseAddrPort("192.0.2.3:51820")
	for _, tt := range []struct {
		name              string
		live, saved, want netip.AddrPort
	}{
		{"cold restart", netip.AddrPort{}, second, second},
		{"warm restart", second, first, second},
		{"live selection takes precedence", first, second, first},
		{"unadvertised live address", withdrawn, second, second},
		{"withdrawn", withdrawn, withdrawn, first},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var live *wgtypes.Peer
			if tt.live.IsValid() {
				live = &wgtypes.Peer{Endpoint: net.UDPAddrFromAddrPort(tt.live)}
			}
			cfg := PeerConfig{AllEndpoints: []netip.AddrPort{first, second}}
			cfg.selectEndpoint(live, tt.saved)
			require.Equal(t, tt.want, cfg.Endpoint)
		})
	}
}

func TestDeviceConfigReplacesRemovedPeer(t *testing.T) {
	var removed, added wgtypes.Key
	removed[0], added[0] = 1, 2
	subnet := netip.MustParsePrefix("10.210.1.0/24")
	addr := netip.MustParseAddrPort("192.0.2.1:51820")
	cfg := Config{PrivateKey: make([]byte, 32), Peers: []PeerConfig{{
		PublicKey: added[:], ManagementIP: netip.MustParseAddr("fdcc::2"), Subnet: &subnet, Endpoint: addr,
	}}}
	device, err := cfg.toDeviceConfig([]wgtypes.Peer{{PublicKey: removed}})
	require.NoError(t, err)
	require.Len(t, device.Peers, 2)
	peer := device.Peers[0]
	require.Equal(t, added, peer.PublicKey)
	require.Equal(t, addr, peer.Endpoint.AddrPort())
	require.Len(t, peer.AllowedIPs, 2)
	require.Equal(t, "fdcc::2/128", peer.AllowedIPs[0].String())
	require.Equal(t, "10.210.1.0/24", peer.AllowedIPs[1].String())
	require.Equal(t, wgtypes.PeerConfig{PublicKey: removed, Remove: true}, device.Peers[1])
}
