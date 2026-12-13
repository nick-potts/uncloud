package caddyconfig

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errMissingBackend = errors.New("waiting for healthy replacement in ingress inventory")

func (s *Server) DrainBackend(ctx context.Context, req *pb.DrainBackendRequest) (*pb.DrainBackendResponse, error) {
	if req.ServiceId == "" || req.OldId == "" || req.OldId == req.ReplacementId || req.ReplacementId == "" {
		return nil, status.Error(codes.InvalidArgument, "expected distinct container IDs, service ID")
	}
	local, err := s.localCaddy(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "inspect Caddy: %v", err)
	}
	if len(local) == 0 {
		return &pb.DrainBackendResponse{Outcome: pb.DrainBackendResponse_NO_PROXY}, nil
	}
	var running string
	for _, ctr := range local {
		if !ctr.State.Running {
			continue
		}
		if running != "" {
			return nil, status.Error(codes.FailedPrecondition, "multiple running Caddy containers")
		}
		running = ctr.ID
	}
	if running == "" {
		return nil, status.Error(codes.FailedPrecondition, "Caddy is stopped")
	}
	for {
		changed, err := s.service.drain(ctx, req, running)
		if !errors.Is(err, errMissingBackend) {
			if err != nil {
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}
			return &pb.DrainBackendResponse{Outcome: pb.DrainBackendResponse_CONFIRMED}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (s *Service) drain(ctx context.Context, req *pb.DrainBackendRequest, running string) (<-chan struct{}, error) {
	s.reconcile.Lock()
	defer s.reconcile.Unlock()
	c := s.controller
	if c == nil {
		return nil, errors.New("Caddy controller unavailable")
	}
	records, changed, err := c.store.Containers()
	if err != nil {
		return nil, err
	}
	if proxy := selectLocalCaddyContainer(records, c.machineID); proxy == nil || !proxy.Running || proxy.ID != running {
		return nil, fmt.Errorf("Caddy container %s is not running", running)
	}
	return changed, c.reconcile(ctx, records, req)
}

func checkBackend(ctx context.Context, records []api.Replica, req *pb.DrainBackendRequest) error {
	var foundOld, foundNew bool
	for _, ctr := range records {
		if ctr.ServiceID != req.ServiceId {
			continue
		}
		if ctr.ID == req.OldId {
			foundOld = true
		}
		if ctr.ID != req.ReplacementId || ctr.MachineID != req.ReplacementMachine {
			continue
		}
		ip := ctr.IP
		if !ip.IsValid() || ip.String() != req.ReplacementIp {
			return fmt.Errorf("replacement %s address differs from Docker", ctr.ID)
		}
		if ctr.Ports != req.ReplacementPorts {
			return fmt.Errorf("replacement %s ports differ from Docker", ctr.ID)
		}
		ports, err := api.ParseServicePorts(ctr.Ports)
		if err != nil {
			return err
		}
		dialer := net.Dialer{Timeout: 3 * time.Second}
		for _, port := range ports {
			if port.Mode != api.PortModeIngress {
				continue
			}
			address := netip.AddrPortFrom(ip, port.ContainerPort)
			conn, err := dialer.DialContext(ctx, "tcp", address.String())
			if err != nil {
				return fmt.Errorf("connect to replacement %s: %w", ctr.ID, err)
			}
			conn.Close()
		}
		foundNew = true
	}
	if !foundNew || !foundOld {
		return errMissingBackend
	}
	return nil
}

// Keep the old ID out of periodic reloads and daemon restarts until inventory catches up.
const drainHeader = "# Drained upstreams: "

func omitDrained(records []api.Replica, saved string, req *pb.DrainBackendRequest) ([]api.Replica, []string) {
	var ids []string
	if line, _, _ := strings.Cut(caddyfileBody(saved), "\n"); strings.HasPrefix(line, drainHeader) {
		ids = strings.Fields(strings.TrimPrefix(line, drainHeader))
	}
	if req != nil {
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == req.ReplacementId })
		ids = append(ids, req.OldId)
	}
	if len(ids) == 0 {
		return records, nil
	}
	// If the replacement fails while another ingress is unavailable, the old
	// backend may still be the only healthy replica of the service.
	serving := make(map[string]bool)
	for _, r := range records {
		if !slices.Contains(ids, r.ID) {
			serving[r.ServiceID] = true
		}
	}
	var omitted []string
	records = slices.DeleteFunc(records, func(r api.Replica) bool {
		if !serving[r.ServiceID] || !slices.Contains(ids, r.ID) {
			return false
		}
		omitted = append(omitted, r.ID)
		return true
	})
	return records, omitted
}
