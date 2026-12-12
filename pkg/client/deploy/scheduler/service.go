package scheduler

import (
	"errors"
	"slices"

	"github.com/psviderski/uncloud/pkg/api"
)

// EligibleMachines returns hosts that match placement and have all required
// Docker volumes, including volumes scheduled by this deployment.
func (s *ClusterState) EligibleMachines(placement api.Placement, volumes []api.VolumeSpec) ([]*Machine, error) {
	var available []*Machine
	for _, m := range s.Machines {
		allowed := placement.Machines
		if len(allowed) != 0 && !slices.Contains(allowed, m.Info.Id) && !slices.Contains(allowed, m.Info.Name) {
			continue
		}
		if m.hasVolumes(volumes) {
			available = append(available, m)
		}
	}
	if len(available) == 0 {
		return nil, errors.New("no machines available that satisfy all constraints")
	}
	return available, nil
}

func (machine *Machine) hasVolumes(volumes []api.VolumeSpec) bool {
	for _, v := range volumes {
		if !slices.ContainsFunc(machine.Volumes, v.MatchesDockerVolume) &&
			!slices.ContainsFunc(machine.planned, v.MatchesDockerVolume) {
			return false
		}
	}
	return true
}
