package operation

import (
	"context"
	"errors"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStopContainerOperation_Format(t *testing.T) {
	t.Parallel()

	op := &StopContainerOperation{
		ServiceName: "app",
		ContainerID: "0f6df6593e1b0123456789abcdef",
		MachineName: "machine-1",
	}

	assert.Equal(t, "-   stop container app/0f6df6593e1b on machine-1", ansi.Strip(op.Format()))
}

func TestStopFirstPreparation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		createErr error
		wantErr   string
		wantCalls []string
	}{
		{
			name: "prepare before cutover",
			wantCalls: []string{
				"create:service",
				"inspect:old",
				"stop:old",
				"start:new",
				"wait:new",
				"remove:old",
			},
		},
		{
			name:      "create failure does not interrupt old container",
			createErr: errors.New("pull failed"),
			wantErr:   "create new container: pull failed",
			wantCalls: []string{"create:service"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cli := &recordingClient{
				oldContainerRunning: true,
				createErr:           tt.createErr,
			}
			op := stopFirstRun()

			err := op.Execute(context.Background(), cli)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantCalls, cli.calls)
		})
	}
}

func stopFirstRun() *RunContainerOperation {
	return &RunContainerOperation{
		ServiceID:   "service-id",
		Spec:        api.ServiceSpec{Name: "service"},
		MachineID:   "machine-id",
		MachineName: "machine",
		Replaces:    &api.ServiceContainer{Container: api.Container{InspectResponse: container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: "old"}}}},
		Order:       api.UpdateOrderStopFirst,
	}
}

type recordingClient struct {
	api.ContainerOperations
	Client
	calls               []string
	oldContainerRunning bool
	createErr           error
	healthErr           error
}

func (c *recordingClient) CreateContainer(
	_ context.Context, _ string, spec api.ServiceSpec,
) (api.CreateContainerResponse, error) {
	c.calls = append(c.calls, "create:"+spec.Name)
	return api.CreateContainerResponse{
		CreateResponse: container.CreateResponse{ID: "new"},
		Name:           "new",
	}, c.createErr
}

func (c *recordingClient) InspectContainer(
	_ context.Context, containerID string,
) (api.MachineServiceContainer, error) {
	c.calls = append(c.calls, "inspect:"+containerID)
	return api.MachineServiceContainer{
		Container: api.ServiceContainer{
			Container: api.Container{InspectResponse: container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					ID:    containerID,
					State: &container.State{Running: c.oldContainerRunning},
				},
			}},
		},
	}, nil
}

func (c *recordingClient) StartContainer(_ context.Context, containerID string) error {
	c.calls = append(c.calls, "start:"+containerID)
	return nil
}

func (c *recordingClient) StopContainer(
	_ context.Context, containerID string, _ container.StopOptions,
) error {
	c.calls = append(c.calls, "stop:"+containerID)
	return nil
}

func (c *recordingClient) RemoveContainer(
	_ context.Context, containerID string, _ container.RemoveOptions,
) error {
	c.calls = append(c.calls, "remove:"+containerID)
	return nil
}

func (c *recordingClient) UpdateContainer(
	_ context.Context, containerID string, _ api.UpdateContainerOptions,
) error {
	c.calls = append(c.calls, "update:"+containerID)
	return nil
}

func (c *recordingClient) CreatePreDeployHookContainer(
	context.Context, string, api.ServiceSpec,
) (api.CreateContainerResponse, error) {
	panic("unexpected CreatePreDeployHookContainer call")
}

func (c *recordingClient) ExecContainer(context.Context, string, string, api.ExecOptions) (int, error) {
	panic("unexpected ExecContainer call")
}

func (c *recordingClient) WaitContainerHealthy(
	_ context.Context, containerID string, _ api.WaitContainerHealthyOptions,
) error {
	c.calls = append(c.calls, "wait:"+containerID)
	return c.healthErr
}

func (c *recordingClient) CreateVolume(
	context.Context, string, volume.CreateOptions,
) (api.MachineVolume, error) {
	panic("unexpected CreateVolume call")
}

func (c *recordingClient) ListVolumes(context.Context, *api.VolumeFilter) ([]api.MachineVolume, error) {
	panic("unexpected ListVolumes call")
}

func (c *recordingClient) RemoveVolume(context.Context, string, string, bool) error {
	panic("unexpected RemoveVolume call")
}

func (c *recordingClient) OnMachine(_, _, _ string) api.ContainerOperations { return c }

type ingressClient struct {
	recordingClient
	routeErr  error
	restarted bool
}

func (c *ingressClient) OnMachine(_, _, _ string) api.ContainerOperations { return c }
func (c *ingressClient) InspectContainer(_ context.Context, id string) (api.MachineServiceContainer, error) {
	c.calls = append(c.calls, "inspect:"+id)
	mc := api.MachineServiceContainer{MachineID: "machine-id"}
	mc.Container.InspectResponse = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: id, State: &container.State{Running: true}},
		Config:            &container.Config{Labels: map[string]string{api.LabelServiceID: "service-id", api.LabelServicePorts: "web.example.com:80/http"}},
		NetworkSettings:   &container.NetworkSettings{},
	}
	if c.restarted {
		mc.Container.State.StartedAt = "later"
	}
	return mc, nil
}

func (c *ingressClient) DrainBackend(_ context.Context, old string, replacement api.MachineServiceContainer, _ []string) error {
	c.calls = append(c.calls, "route:"+old+">"+replacement.Container.ID)
	c.restarted = c.routeErr == nil
	return c.routeErr
}

func TestStartFirstKeepsOldBackend(t *testing.T) {
	op := stopFirstRun()
	op.Order = api.UpdateOrderStartFirst
	op.Replaces.State = &container.State{Running: true}
	op.Replaces.Config = &container.Config{Labels: map[string]string{api.LabelServiceID: op.ServiceID}}
	port, err := api.ParsePortSpec("web.example.com:80/http")
	require.NoError(t, err)
	op.Spec.Ports = []api.PortSpec{port}
	cli := &ingressClient{routeErr: errors.New("reader offline")}
	require.ErrorContains(t, op.Execute(t.Context(), cli), "reader offline")
	require.Equal(t, []string{"create:service", "start:new", "wait:new", "inspect:new", "route:old>new"}, cli.calls)
	cli = &ingressClient{}
	require.ErrorContains(t, op.Execute(t.Context(), cli), "changed during ingress verification")
	require.Equal(t, []string{"create:service", "start:new", "wait:new", "inspect:new", "route:old>new", "inspect:new"}, cli.calls)
}

func TestReplacementHealthFailure(t *testing.T) {
	for _, order := range []string{api.UpdateOrderStartFirst, api.UpdateOrderStopFirst} {
		t.Run(order, func(t *testing.T) {
			op := stopFirstRun()
			op.Order = order
			cli := &recordingClient{oldContainerRunning: true, healthErr: errors.New("unhealthy")}
			var failed *ContainerHealthError
			require.ErrorAs(t, op.Execute(t.Context(), cli), &failed)
			require.Equal(t, "new", failed.ContainerID)
			if order == api.UpdateOrderStopFirst {
				require.Equal(t, []string{"create:service", "inspect:old", "stop:old", "start:new", "wait:new", "stop:new", "start:old"}, cli.calls)
			} else {
				require.Equal(t, []string{"create:service", "start:new", "wait:new", "stop:new"}, cli.calls)
			}
		})
	}
}
