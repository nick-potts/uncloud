//go:build darwin

package network

import (
	"errors"
	"net/netip"
)

type WireGuardNetwork struct{}

func NewWireGuardNetwork() (*WireGuardNetwork, error) {
	return &WireGuardNetwork{}, nil
}

func (n *WireGuardNetwork) Configure(config Config) error {
	return errors.New("not implemented on darwin")
}

func (n *WireGuardNetwork) Refresh() (bool, error) {
	return false, errors.New("not implemented on darwin")
}

func (n *WireGuardNetwork) PreferredEndpoints() map[string]netip.AddrPort {
	return nil
}

func (n *WireGuardNetwork) Cleanup() error {
	return errors.New("not implemented on darwin")
}
