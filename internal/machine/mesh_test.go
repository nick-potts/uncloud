package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/cluster"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/internal/testwaypost"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Two clients in one process exercise the normal Uncloud handlers, including
// admission, target resolution, service lookup and member removal.
func TestMeshTwoMachines(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	a, b := store.New(), store.New()
	ready := make(chan struct{})
	close(ready)
	entry := &Machine{store: a, clusterReady: ready}
	add := func(name string, key byte) *pb.MachineInfo {
		t.Helper()
		m := &pb.MachineInfo{Name: name, Network: &pb.NetworkConfig{
			PublicKey: bytes.Repeat([]byte{key}, pb.KeyLen),
			Endpoints: []*pb.IPPort{pb.NewIPPort(netip.MustParseAddrPort("192.0.2.1:51820"))},
		}}
		members, _, err := a.Machines()
		require.NoError(t, err)
		require.NoError(t, cluster.Assign(cluster.DefaultNetwork, members, m))
		return m
	}
	first := add("alpha", 1)
	require.Error(t, b.PublishContainers(ctx, nil))
	// Assigning an address has no effect until the operator signs it.
	machines, _, err := a.Machines()
	require.NoError(t, err)
	require.Empty(t, machines)
	a.Restore(map[string]*pb.MachineInfo{first.Id: first}, nil)
	second := add("beta", 2)
	require.NotEqual(t, first.Network.Subnet.String(), second.Network.Subnet.String())
	pair := testwaypost.Connect(t, ctx, first, second, a, b)
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	require.Error(t, b.PublishMachine(ctx, first))
	// The signed assignment wins even when an owner claims its peer's addresses.
	reserved := second.Network
	second.Network = first.Network
	second.DockerVersion = "v2"
	second.CaddyIngress = true
	require.NoError(t, b.PublishMachine(ctx, second))
	for {
		machines, ch, err := a.Machines()
		require.NoError(t, err)
		if machines[1].DockerVersion == "v2" {
			require.True(t, proto.Equal(machines[1].Network, reserved))
			require.False(t, machines[1].CaddyIngress, "machine granted itself certificate access")
			break
		}
		await(ch)
	}
	require.Eventually(t, func() bool {
		members, err := entry.ListMachines(ctx, &emptypb.Empty{})
		return err == nil && len(members.Machines) == 2 && members.Machines[1].State == pb.MachineMember_UP
	}, time.Second, time.Millisecond)
	members, err := entry.ListMachines(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, members.Machines, 2)
	require.Equal(t, pb.MachineMember_UP, members.Machines[1].State)
	require.Equal(t, "v2", members.Machines[1].Machine.DockerVersion)

	operator, err := client.Visit(ctx, pair.Admin, first.Id)
	require.NoError(t, err)
	defer operator.Close()
	require.Error(t, operator.SetCaddyIngress(ctx, []string{"unknown"}))
	for _, ids := range [][]string{{first.Id}, {second.Id}, nil, {second.Id}} {
		require.NoError(t, operator.SetCaddyIngress(ctx, ids))
		for _, replica := range []*store.Store{a, b} {
			require.Eventually(t, func() bool {
				active, _ := replica.Ingress()
				return slices.Equal(active, ids)
			}, 3*time.Second, 10*time.Millisecond)
		}
	}

	// Even identical Docker IDs belong to separate publishers.
	containerFor := func(service string) []api.Replica {
		return []api.Replica{{ID: "same-id", Image: service + ":v1", ServiceID: "id-" + service, ServiceName: service}}
	}
	const privateTemplate = "private-template"
	local := containerFor("web")
	local[0].Caddy = privateTemplate
	require.NoError(t, a.PublishContainers(ctx, local))
	require.NoError(t, b.PublishContainers(ctx, containerFor("jobs")))
	for _, replica := range []*store.Store{a, b} {
		for {
			records, ch, err := replica.Containers()
			require.NoError(t, err)
			if len(records) == 2 {
				break
			}
			await(ch)
		}
	}
	all, changed, err := b.Containers()
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.True(t, all[0].Caddy == privateTemplate || all[1].Caddy == privateTemplate)
	require.NoError(t, a.PublishContainers(ctx, local))
	tooLarge := containerFor("jobs")
	tooLarge[0].Image = strings.Repeat("x", 4<<20)
	require.ErrorContains(t, b.PublishContainers(ctx, tooLarge), "oversize")
	kept, _, err := b.Containers()
	require.NoError(t, err)
	require.Equal(t, all, kept)
	select {
	case <-changed:
		t.Fatal("identical inventory triggered reconciliation")
	default:
	}

	srv := newReader(&Machine{store: b})
	l, err := net.Listen("unix", t.TempDir()+"/entry")
	require.NoError(t, err)
	go srv.Serve(l)
	defer srv.Stop()
	conn, err := grpc.NewClient("unix://"+l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	cli := client.Client{ObservationsClient: pb.NewObservationsClient(conn)}
	services, err := cli.ListServices(ctx)
	require.NoError(t, err)
	require.Len(t, services, 2)
	for _, svc := range services {
		require.Len(t, svc.Containers, 1)
		payload, err := json.Marshal(svc)
		require.NoError(t, err)
		require.NotContains(t, string(payload), privateTemplate)
		if svc.Name == "web" {
			require.True(t, svc.Containers[0].CustomIngress)
			require.Equal(t, first.Id, svc.Containers[0].MachineId)
		}
	}

	// A failed inspection preserves the old inventory. An empty successful
	// snapshot withdraws only the local machine's contribution.
	require.Error(t, a.PublishContainers(ctx, []api.Replica{{}}))
	require.NoError(t, a.PublishContainers(ctx, nil))
	await(changed)
	services, err = cli.ListServices(ctx)
	require.NoError(t, err)
	require.Len(t, services, 1)
	require.Equal(t, "jobs", services[0].Name)
	left, changed, err := a.Containers()
	require.NoError(t, err)
	require.Len(t, left, 1)
	require.Equal(t, second.Id, left[0].MachineID)
	pair.Remove(second.Id)
	for {
		members, ch, err := a.Machines()
		require.NoError(t, err)
		if len(members) == 1 {
			break
		}
		await(ch)
	}
	select {
	case <-changed:
	default:
		t.Fatal("reader was not notified of removal")
	}
	// An owner can still publish locally. A new publication is never admission.
	_ = b.PublishContainers(ctx, containerFor("other"))
	active, _ := a.Ingress()
	require.Empty(t, active)
	left, _, err = a.Containers()
	require.NoError(t, err)
	require.Empty(t, left)
}
