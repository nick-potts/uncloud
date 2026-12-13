package deploy

import (
	"context"
	"errors"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/operation"
	"github.com/stretchr/testify/require"
)

type scaleClient struct {
	Client
	services    map[string]api.Service
	err         error
	queries     [][]string
	volumeReads int
}

func (c *scaleClient) ListMachines(context.Context, []string) (api.MachineMembersList, error) {
	return api.MachineMembersList{
		{Machine: &pb.MachineInfo{Id: "a", Name: "alpha"}},
		{Machine: &pb.MachineInfo{Id: "b", Name: "beta"}},
	}, nil
}

func (c *scaleClient) InspectServices(_ context.Context, names []string) (map[string]api.Service, error) {
	c.queries = append(c.queries, names)
	return c.services, c.err
}

func (c *scaleClient) ListVolumes(context.Context, *api.VolumeFilter) ([]api.MachineVolume, error) {
	c.volumeReads++
	return []api.MachineVolume{{MachineID: "a", Volume: volume.Volume{Name: "data"}}}, nil
}

func TestPlanScale(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	ctr := newServiceContainer("replica", container.State{Status: "running", Running: true})
	ctr.ServiceSpec = api.ServiceSpec{
		Name: "web", Mode: api.ServiceModeReplicated, Replicas: 1,
		Container: api.ContainerSpec{Image: "nginx:1"},
		PreDeploy: &api.PreDeployHook{Command: []string{"prepare"}},
	}
	web := api.Service{
		ID: id, Name: "web", Mode: api.ServiceModeReplicated,
		Containers:     []api.MachineServiceContainer{{MachineID: "a", Container: ctr}},
		HookContainers: []api.MachineServiceContainer{{MachineID: "b", Container: newServiceContainer("hook", container.State{})}},
	}
	cli := &scaleClient{services: map[string]api.Service{
		"web":   web,
		"caddy": {Containers: []api.MachineServiceContainer{{MachineID: "b"}}},
	}}

	_, _, err := PlanScale(t.Context(), cli, "web", 0)
	require.ErrorContains(t, err, "zero replicas")

	cli.err = errors.New("failed to list containers on beta")
	_, _, err = PlanScale(t.Context(), cli, "web", 1)
	require.ErrorIs(t, err, cli.err)
	cli.err = nil

	plan, current, err := PlanScale(t.Context(), cli, id, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, current)
	require.Equal(t, "web", plan.ServiceName)
	require.Empty(t, plan.Operations)

	cli.queries = nil
	plan, current, err = PlanScale(t.Context(), cli, id, 2)
	require.NoError(t, err)
	require.Equal(t, [][]string{{id, "caddy"}}, cli.queries)
	require.Zero(t, cli.volumeReads)
	require.EqualValues(t, 1, current)
	require.Equal(t, id, plan.ServiceID)
	require.Len(t, plan.Operations, 3)
	require.Equal(t, "hook", plan.Operations[0].(*operation.RemoveContainerOperation).Container.ID)
	require.IsType(t, &operation.RunPreDeployOperation{}, plan.Operations[1])
	run := plan.Operations[2].(*operation.RunContainerOperation)
	require.Equal(t, []string{"b"}, run.Result.Proxies)
	require.Equal(t, "b", run.MachineID)

	spec := &web.Containers[0].Container.ServiceSpec
	spec.Volumes = []api.VolumeSpec{{Name: "data", Type: api.VolumeTypeVolume, VolumeOptions: &api.VolumeOptions{Name: "data"}}}
	spec.Container.VolumeMounts = []api.VolumeMount{{VolumeName: "data", ContainerPath: "/data"}}
	plan, _, err = PlanScale(t.Context(), cli, "web", 2)
	require.NoError(t, err)
	require.Equal(t, 1, cli.volumeReads)
	require.Len(t, plan.Operations, 3)
	require.Equal(t, "a", plan.Operations[2].(*operation.RunContainerOperation).MachineID)

	web.Containers = nil
	cli.services["web"] = web
	_, _, err = PlanScale(t.Context(), cli, "web", 2)
	require.ErrorContains(t, err, "no replicas")
}
