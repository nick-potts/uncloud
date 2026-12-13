package network

import (
	"net"
	"net/netip"

	"github.com/psviderski/uncloud/internal/secret"
)

type Config struct {
	// Subnet is the IPv4 address range allocated to the machine. The machine's IP address is the first address
	// in the subnet. Other IP addresses are allocated to containers running on the machine.
	Subnet netip.Prefix
	// ManagementIP keeps the machine reachable at its published WireGuard IPv6 address.
	// Waypost handles the built-in management traffic independently.
	ManagementIP netip.Addr
	// WireGuardPort is the UDP port WireGuard listens on. Zero means the default port (51820).
	WireGuardPort int `json:",omitempty"`
	// MTU of the WireGuard interface. Use EffectiveMTU to get the default if not set (zero).
	MTU        int `json:",omitempty"`
	PrivateKey secret.Secret
	PublicKey  secret.Secret
	// Endpoints are this machine's own WireGuard endpoints advertised to other machines.
	Endpoints []netip.AddrPort `json:",omitempty"`
}

type PeerConfig struct {
	Subnet       netip.Prefix
	ManagementIP netip.Addr
	Endpoints    []netip.AddrPort
	PublicKey    secret.Secret
}

// IsConfigured returns true if the configuration is complete to establish a WireGuard network.
func (c Config) IsConfigured() bool {
	return c.Subnet.IsValid() && c.ManagementIP.IsValid() && c.PrivateKey != nil && c.PublicKey != nil
}

// EffectiveWireGuardPort returns the WireGuard listen port for this config. If WireGuardPort is not set (zero),
// it returns the default WireGuard port.
func (c Config) EffectiveWireGuardPort() int {
	if c.WireGuardPort != 0 {
		return c.WireGuardPort
	}
	return DefaultWireGuardPort
}

// EffectiveMTU returns the MTU for the WireGuard interface. Falls back to MaxWireGuardMTU if not set (zero).
func (c Config) EffectiveMTU() int {
	if c.MTU != 0 {
		return c.MTU
	}
	return MaxWireGuardMTU
}

// A signed assignment always includes the machine subnet and its management address.
func (p PeerConfig) allowedIPs() []net.IPNet {
	return []net.IPNet{hostNetwork(p.ManagementIP), prefixToIPNet(p.Subnet)}
}
