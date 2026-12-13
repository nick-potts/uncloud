package scheduler

import (
	"fmt"
	"slices"
	"strings"

	mapset "github.com/deckarep/golang-set/v2"
	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/pkg/api"
)

// VolumeScheduler plans missing Docker volumes for a multi-service deployment.
type VolumeScheduler struct {
	state    *ClusterState
	services []api.ServiceSpec
	volumes  map[string]*mountedVolume
}

type mountedVolume struct {
	spec               api.VolumeSpec
	services           []string
	owners             mapset.Set[string]
	global, replicated bool
}

// NewVolumeScheduler validates all references to the same Docker volume, including aliases.
func NewVolumeScheduler(state *ClusterState, specs []api.ServiceSpec) (*VolumeScheduler, error) {
	s := &VolumeScheduler{state: state, volumes: make(map[string]*mountedVolume)}
	names := make(map[string]bool)
	for _, spec := range specs {
		if err := spec.Validate(); err != nil {
			return nil, fmt.Errorf("invalid service spec: %w", err)
		}
		if names[spec.Name] {
			return nil, fmt.Errorf("duplicate service name: '%s'", spec.Name)
		}
		names[spec.Name] = true

		mounts := spec.MountedDockerVolumes()
		if len(mounts) == 0 {
			continue
		}
		s.services = append(s.services, spec)
		for _, v := range mounts {
			v = v.SetDefaults()
			v.Name = v.DockerVolumeName()
			volume := s.volumes[v.Name]
			if volume == nil {
				volume = &mountedVolume{spec: v, owners: mapset.NewSet[string]()}
				s.volumes[v.Name] = volume
			} else if !volume.spec.Equals(v) {
				return nil, fmt.Errorf("volume '%s' is defined multiple times with different options", v.Name)
			}
			volume.services = append(volume.services, spec.Name)
			if spec.Mode == api.ServiceModeGlobal {
				volume.global = true
			} else {
				volume.replicated = true
			}
		}
	}

	for _, machine := range state.Machines {
		for _, vol := range machine.Volumes {
			volume := s.volumes[vol.Name]
			if volume == nil {
				continue
			}
			if !volume.spec.MatchesDockerVolume(vol) {
				return nil, fmt.Errorf("volume '%s' specification does not match the existing volume "+
					"on machine '%s'. Use a different volume name or adjust the volume options to match "+
					"the existing volume. You can also remove the existing volume from the machine(s) with "+
					"'uc volume rm' (WARNING: the data will be lost) and run the deployment again to create "+
					"a new volume with the correct specification", vol.Name, machine.Info.Name)
			}
			volume.owners.Add(machine.Info.Id)
		}
	}
	return s, nil
}

// Schedule returns the volumes to create by machine ID and records them on the
// cluster state only after all placement constraints have been satisfied.
func (s *VolumeScheduler) Schedule() (map[string][]api.VolumeSpec, error) {
	if len(s.volumes) == 0 {
		return nil, nil
	}
	eligible := make(map[string]mapset.Set[string])
	for _, spec := range s.services {
		machines, err := s.state.EligibleMachines(spec.Placement, nil)
		if err != nil {
			return nil, fmt.Errorf("schedule service '%s': %w", spec.Name, err)
		}
		ids := mapset.NewSetWithSize[string](len(machines))
		for _, machine := range machines {
			ids.Add(machine.Info.Id)
		}
		eligible[spec.Name] = ids
	}

	// Existing copies constrain each service independently. Two services can
	// use different copies of the same volume without sharing a machine.
	required := make(map[string][]string)
	missing := make(map[string][]*mountedVolume)
	for name, v := range s.volumes {
		if v.global {
			continue
		}
		for _, service := range v.services {
			if v.owners.Cardinality() == 0 {
				missing[service] = append(missing[service], v)
				continue
			}
			required[service] = append(required[service], name)
			eligible[service] = eligible[service].Intersect(v.owners)
			if eligible[service].Cardinality() == 0 {
				return nil, fmt.Errorf("unable to find a machine that satisfies service '%s' "+
					"placement constraints and has all required volumes: '%s'", service, strings.Join(required[service], "', '"))
			}
		}
	}

	scheduled := make(map[string][]api.VolumeSpec)
	for name, v := range s.volumes {
		if !v.global {
			continue
		}
		if v.replicated {
			return nil, fmt.Errorf("volume '%s' cannot be shared between global and replicated services: "+
				"global services require the volume on all machines while replicated services require "+
				"co-location with the volume", name)
		}
		hosts := mapset.NewSet[string]()
		for _, service := range v.services {
			hosts = hosts.Union(eligible[service])
		}
		for _, id := range hosts.Difference(v.owners).ToSlice() {
			scheduled[id] = append(scheduled[id], v.spec)
		}
	}

	// Each missing replicated volume gets one copy. Walk the connected
	// services and volumes once to choose a common machine for the whole group.
	seen := make(map[*mountedVolume]bool)
	for service := range missing {
		hosts := eligible[service]
		var group []api.VolumeSpec
		queue := missing[service]
		delete(missing, service)
		for len(queue) > 0 {
			v := queue[0]
			queue = queue[1:]
			if seen[v] {
				continue
			}
			seen[v] = true
			group = append(group, v.spec)
			for _, user := range v.services {
				if missing[user] == nil {
					continue
				}
				hosts = hosts.Intersect(eligible[user])
				if hosts.Cardinality() == 0 {
					return nil, fmt.Errorf("unable to find a machine that satisfies placement constraints "+
						"for services '%s' that must be placed together to share volume '%s'",
						strings.Join(v.services, "', '"), v.spec.Name)
				}
				queue = append(queue, missing[user]...)
				delete(missing, user)
			}
		}
		id := slices.Min(hosts.ToSlice())
		scheduled[id] = append(scheduled[id], group...)
	}

	for _, m := range s.state.Machines {
		for _, spec := range scheduled[m.Info.Id] {
			opts := spec.DockerCreateOptions()
			m.planned = append(m.planned, volume.Volume{Name: opts.Name, Driver: opts.Driver, Options: opts.DriverOpts})
		}
	}
	return scheduled, nil
}
