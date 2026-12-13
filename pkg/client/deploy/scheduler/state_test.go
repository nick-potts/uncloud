package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
)

type unavailableVolumes struct{ Client }

func (unavailableVolumes) ListMachines(context.Context, []string) (api.MachineMembersList, error) {
	return nil, nil
}

func (unavailableVolumes) ListVolumes(context.Context, *api.VolumeFilter) ([]api.MachineVolume, error) {
	return nil, errors.New("volume owner offline")
}

func TestStatelessPlanDoesNotRequireVolumeDiscovery(t *testing.T) {
	_, err := InspectClusterState(t.Context(), unavailableVolumes{}, false)
	require.NoError(t, err)
	_, err = InspectClusterState(t.Context(), unavailableVolumes{}, true)
	require.ErrorContains(t, err, "volume owner offline")
}

type inspection struct {
	unavailableVolumes
	names []string
}

func (c *inspection) InspectServices(_ context.Context, names []string) (map[string]api.Service, error) {
	c.names = names
	return map[string]api.Service{
		"caddy": {Containers: []api.MachineServiceContainer{
			{MachineID: "east"}, {MachineID: "east"}, {MachineID: "west"},
		}},
	}, nil
}

func TestPlanningIncludesEveryIngressOwner(t *testing.T) {
	cli := &inspection{}
	_, err := InspectClusterState(t.Context(), cli, false, "")
	require.NoError(t, err)
	require.Empty(t, cli.names, "an unnamed run needs no service inspection")
	state, err := InspectClusterState(t.Context(), cli, false, "web")
	require.NoError(t, err)
	require.Equal(t, []string{"web", "caddy"}, cli.names)
	require.ElementsMatch(t, []string{"east", "west"}, state.Proxies, "include inactive and duplicate copies once")
}
