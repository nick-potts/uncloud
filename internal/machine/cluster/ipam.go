package cluster

import (
	"bytes"
	"fmt"
	"net/netip"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/network"
	"github.com/psviderski/uncloud/pkg/api"
	"go4.org/netipx"
)

const DefaultSubnetBits = 24

var DefaultNetwork = netip.MustParsePrefix("10.210.0.0/16")

// Assign fills in a machine offer before the operator signs it. Offline members
// keep their subnets. Only the signed invitation reserves the allocation.
func Assign(prefix netip.Prefix, members []*pb.MachineInfo, offer *pb.MachineInfo) error {
	if offer.Name == "" {
		names := make([]string, len(members))
		for i, m := range members {
			names[i] = m.Name
		}
		name, err := DefaultMachineName(offer.Hostname, names)
		if err != nil {
			return err
		}
		offer.Name = name
	}
	if err := api.ValidateMachineName(offer.Name); err != nil {
		return err
	}
	if !prefix.Addr().Is4() || prefix.Bits() == 0 || prefix.Bits() > DefaultSubnetBits {
		return fmt.Errorf("invalid cluster network %s", prefix)
	}
	cfg := offer.Network
	if len(cfg.GetEndpoints()) == 0 {
		return fmt.Errorf("no WireGuard endpoints for %s", offer.Name)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	var available netipx.IPSetBuilder
	available.AddPrefix(prefix.Masked())
	for _, m := range members {
		if m.Name == offer.Name {
			return fmt.Errorf("machine with name %q already exists", m.Name)
		}
		if bytes.Equal(m.Network.PublicKey, cfg.PublicKey) {
			return fmt.Errorf("machine already enrolled as %q", m.Name)
		}
		subnet, err := m.Network.Subnet.ToPrefix()
		if err != nil || !prefix.Contains(subnet.Addr()) || subnet.Bits() != DefaultSubnetBits {
			return fmt.Errorf("invalid subnet for %s in %s", m.Name, prefix)
		}
		available.RemovePrefix(subnet)
	}
	free, err := available.IPSet()
	if err != nil {
		return err
	}
	subnet, _, ok := free.RemoveFreePrefix(DefaultSubnetBits)
	if !ok {
		return fmt.Errorf("no available subnet in %s", prefix)
	}
	cfg.Subnet = pb.NewIPPrefix(subnet)
	cfg.ManagementIp = pb.NewIP(network.ManagementIP(cfg.PublicKey))
	offer.Id, err = NewMachineID()
	return err
}
