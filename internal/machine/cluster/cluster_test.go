package cluster

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
)

func TestAssign(t *testing.T) {
	offer := func(key byte) *pb.MachineInfo {
		return &pb.MachineInfo{
			Hostname: "worker",
			Network: &pb.NetworkConfig{
				PublicKey: bytes.Repeat([]byte{key}, pb.KeyLen),
				Endpoints: []*pb.IPPort{pb.NewIPPort(netip.MustParseAddrPort("192.0.2.1:51820"))},
			},
		}
	}
	prefix := netip.MustParsePrefix("10.55.32.0/23")
	first, second := offer(1), offer(2)
	require.NoError(t, Assign(prefix, nil, first))
	require.Equal(t, "worker", first.Name)
	members := []*pb.MachineInfo{first}
	require.NoError(t, Assign(prefix, members, second))
	require.Equal(t, "worker-1", second.Name)
	require.NotEqual(t, first.Id, second.Id)
	require.NotEqual(t, first.Network.Subnet.String(), second.Network.Subnet.String())
	require.ErrorContains(t, Assign(prefix, members, offer(1)), "already enrolled")
	require.ErrorContains(t, Assign(prefix, append(members, second), offer(3)), "no available subnet")
	third := offer(3)
	require.NoError(t, Assign(prefix, []*pb.MachineInfo{second}, third))
	require.Equal(t, first.Network.Subnet.String(), third.Network.Subnet.String())
	require.ErrorContains(t, Assign(DefaultNetwork, members, offer(4)), "invalid subnet")

	for _, name := range []string{"VPS1", "worker.example", "rr", "nearest", "c337f00600de51ef4375c9a9a267dba5"} {
		m := offer(4)
		m.Name = name
		require.ErrorContains(t, Assign(prefix, nil, m), "invalid machine name")
		require.Empty(t, m.Id)
	}
}
