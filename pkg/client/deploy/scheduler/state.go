package scheduler

import (
	"context"
	"fmt"
	"slices"

	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
)

// ClusterState represents the current and planned state of machines and their resources in the cluster.
type ClusterState struct {
	Machines []*Machine
	Services map[string]api.Service
	// Proxies include stopped copies. An unreachable proxy cannot confirm retirement.
	Proxies []string
}

type Machine struct {
	Info    *pb.MachineInfo
	Volumes []volume.Volume
	// Only placement can count planned copies. They provide no evidence that data already exists.
	planned []volume.Volume
}

type Client interface {
	api.MachineClient
	api.VolumeClient
	InspectServices(context.Context, []string) (map[string]api.Service, error)
}

// InspectClusterState creates a new cluster state by inspecting the machines using the cluster client.
func InspectClusterState(ctx context.Context, cli Client, withVolumes bool, services ...string) (*ClusterState, error) {
	machineMembers, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}

	state := &ClusterState{}
	for _, m := range machineMembers {
		state.Machines = append(state.Machines, &Machine{Info: m.Machine})
	}
	if withVolumes {
		if err := state.InspectVolumes(ctx, cli); err != nil {
			return nil, err
		}
	}
	if len(services) > 0 && services[0] != "" {
		// Read all replicas, including ingress, in the same live Docker request per owner.
		if !slices.Contains(services, api.CaddyServiceName) {
			services = append(services, api.CaddyServiceName)
		}
		state.Services, err = cli.InspectServices(ctx, services)
		if err != nil {
			return nil, fmt.Errorf("inspect services: %w", err)
		}
		caddy := state.Services[api.CaddyServiceName]
		state.Proxies = caddy.MachineIDs()
	}
	return state, nil
}

// InspectVolumes loads existing Docker volumes for placement on the inspected machines.
func (s *ClusterState) InspectVolumes(ctx context.Context, cli api.VolumeClient) error {
	volumes, err := cli.ListVolumes(ctx, nil)
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	for _, m := range s.Machines {
		m.Volumes = nil
		for _, v := range volumes {
			if v.MachineID == m.Info.Id {
				m.Volumes = append(m.Volumes, v.Volume)
			}
		}
	}
	return nil
}

// Machine returns the machine with the given name or ID from the cluster state.
func (s *ClusterState) Machine(nameOrID string) (*Machine, bool) {
	for _, m := range s.Machines {
		if m.Info.Id == nameOrID || m.Info.Name == nameOrID {
			return m, true
		}
	}
	return nil, false
}

// MachineName returns the machine name by ID from the cluster state. If the id is not found, ("", false) is returned.
func (s *ClusterState) MachineName(id string) (string, bool) {
	if m, ok := s.Machine(id); ok {
		return m.Info.Name, true
	}
	return "", false
}
