package machine

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/network"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// PrepareMachine reports public local facts. The operator assigns the name and subnet.
func (m *Machine) PrepareMachine(ctx context.Context, req *pb.PrepareMachineRequest) (*pb.MachineOffer, error) {
	if m.Initialised() {
		return &pb.MachineOffer{Machine: m.Info(ctx)}, nil
	}
	if err := checkDNSPortAvailable(); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	key, err := waypost.Key(ctx, m.postDir)
	if err != nil {
		return nil, err
	}
	port := req.WireguardPort
	if port == 0 {
		port = network.DefaultWireGuardPort
	}
	cfg := &pb.NetworkConfig{PublicKey: m.state.Network.PublicKey, WireguardPort: port, Endpoints: req.WireguardEndpoints}
	host, _ := os.Hostname()
	info := &pb.MachineInfo{Hostname: host, Network: cfg}
	var public netip.Addr
	if req.DetectPublicIp || len(cfg.Endpoints) == 0 {
		public, _ = network.GetPublicIP()
	}
	if req.DetectPublicIp && public.IsValid() {
		info.PublicIp = pb.NewIP(public)
	}
	if len(cfg.Endpoints) == 0 {
		ips, err := network.ListRoutableIPs()
		if err != nil {
			return nil, err
		}
		if public.IsValid() && !slices.Contains(ips, public) {
			ips = append(ips, public)
		}
		for _, addr := range ips {
			cfg.Endpoints = append(cfg.Endpoints, pb.NewIPPort(netip.AddrPortFrom(addr, uint16(port))))
		}
	}
	return &pb.MachineOffer{WaypostKey: key, Machine: info}, nil
}

// First boot and every restart load the same signed assignment. A crash
// after saving the invitation cannot leave a half-configured membership.
func (m *Machine) applyAssignment(info *pb.MachineInfo) error {
	state := m.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := api.ValidateMachineName(info.Name); err != nil {
		return err
	}
	cfg := info.Network
	if !state.Network.PublicKey.Equal(cfg.PublicKey) {
		return fmt.Errorf("invitation is for a different WireGuard key")
	}
	if state.ID != "" {
		if state.ID != info.Id {
			return fmt.Errorf("invited as %q, configured as %q", info.Id, state.ID)
		}
		return nil
	}

	// The store has validated the network. The owner can later change
	// its own display name, endpoints and public address.
	state.ID, state.Name = info.Id, info.Name
	state.Network.Subnet, _ = cfg.Subnet.ToPrefix()
	state.Network.ManagementIP, _ = cfg.ManagementIp.ToAddr()
	state.Network.WireGuardPort = int(cfg.WireguardPort)
	state.Network.MTU = int(cfg.WireguardMtu)
	if state.Network.MTU == 0 {
		state.Network.MTU = network.DetectMTU()
	}
	state.Network.Endpoints = endpointsToAddrPorts(cfg.Endpoints)
	if info.PublicIp != nil {
		ip, err := info.PublicIp.ToAddr()
		if err != nil {
			return err
		}
		state.PublicIP = ip
	}
	return state.Save()
}

func (m *Machine) InstallInvitation(ctx context.Context, invite *wrapperspb.BytesValue) (*emptypb.Empty, error) {
	if err := m.saveInvitation(invite.Value); err != nil {
		return nil, err
	}
	select {
	case <-m.clusterReady:
		return &emptypb.Empty{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Machine) saveInvitation(data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.invited:
		return status.Error(codes.AlreadyExists, "machine already enrolled")
	default:
	}
	path := filepath.Join(m.postDir, "invite")
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	close(m.invited)
	return nil
}

func (m *Machine) runWaypost(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-m.invited:
	}
	wp := m.waypost()
	err := waypost.Serve(ctx, m.postDir, func() error {
		assignment, err := m.store.Attach(ctx, wp)
		if err != nil {
			return err
		}
		if err := m.applyAssignment(assignment); err != nil {
			return err
		}
		close(m.postReady)
		return nil
	})
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (m *Machine) waypost() *waypost.Node {
	return waypost.Open(filepath.Join(m.postDir, "node.sock"))
}
