package operation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
)

type hookClient struct {
	api.ContainerOperations
	Client
	exit    int64
	stopped bool
	machine string
}

func (c *hookClient) CreatePreDeployHookContainer(context.Context, string, api.ServiceSpec) (api.CreateContainerResponse, error) {
	return api.CreateContainerResponse{CreateResponse: container.CreateResponse{ID: "hook"}}, nil
}
func (c *hookClient) StartContainer(context.Context, string) error { return nil }
func (c *hookClient) WaitForExit(ctx context.Context, id string) (int64, error) {
	return c.exit, ctx.Err()
}

func (c *hookClient) StopContainer(ctx context.Context, id string, _ container.StopOptions) error {
	c.stopped = ctx.Err() == nil && id == "hook" && c.machine == "worker"
	return nil
}

func TestHookExit(t *testing.T) {
	op := RunPreDeployOperation{MachineID: "worker", Spec: api.ServiceSpec{Name: "web", PreDeploy: &api.PreDeployHook{}}}
	cli := &hookClient{}
	require.NoError(t, op.Execute(t.Context(), cli))
	cli.exit = 23
	var failed *PreDeployHookError
	err := op.Execute(t.Context(), cli)
	require.ErrorAs(t, err, &failed)
	require.ErrorContains(t, err, "exit code: 23")
	require.False(t, cli.stopped)

	op.Spec.PreDeploy.Timeout = new(time.Duration)
	err = op.Execute(t.Context(), cli)
	require.ErrorAs(t, err, &failed)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, cli.stopped)

	cli.stopped = false
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = op.Execute(ctx, cli)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.As(err, &failed))
	require.True(t, cli.stopped)
}

func (c *hookClient) OnMachine(id, _, _ string) api.ContainerOperations { c.machine = id; return c }
