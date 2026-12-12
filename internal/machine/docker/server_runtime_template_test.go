package docker

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCreateServiceContainer_RejectsRuntimeTemplateError(t *testing.T) {
	t.Parallel()

	desiredSpec := api.ServiceSpec{
		Name: "web",
		Container: api.ContainerSpec{
			Image: "busybox:latest",
			VolumeMounts: []api.VolumeMount{
				{VolumeName: "data", ContainerPath: "/data"},
			},
		},
		Volumes: []api.VolumeSpec{
			{
				Name: "data",
				Type: api.VolumeTypeBind,
				BindOptions: &api.BindOptions{
					// Early validation takes the valid branch. Rendering with the real container name takes the invalid one.
					HostPath: `/host/{{if eq .Container.Name "web-a1b2"}}{{.Container.ID}}{{else}}valid{{end}}`,
				},
			},
		},
	}
	specJSON, err := json.Marshal(desiredSpec)
	require.NoError(t, err)

	server := &Server{service: NewService(nil, t.TempDir())}
	_, err = server.CreateServiceContainer(context.Background(), &pb.CreateServiceContainerRequest{
		ServiceId:     strings.Repeat("a", 32),
		ServiceSpec:   specJSON,
		ContainerName: "web-a1b2",
	})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.ErrorContains(t, err, "render runtime template in bind volume 'data' host path")
}

func TestCreateServiceContainer_SavesSpecWithoutRuntimeOverrides(t *testing.T) {
	spec := api.ServiceSpec{
		Name: "web",
		Container: api.ContainerSpec{
			Image:  "busybox:latest",
			Env:    api.EnvVars{"ROLE": "web"},
			Labels: map[string]string{"app": "example"},
		},
		PreDeploy: &api.PreDeployHook{Command: []string{"true"}, Env: api.EnvVars{"ROLE": "hook"}},
	}
	data, err := json.Marshal(spec)
	require.NoError(t, err)

	client := NewMockAPIClient(t)
	client.EXPECT().ContainerCreate(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "web-hook").
		Return(container.CreateResponse{ID: "hook"}, nil)
	s := &Server{
		client:        client,
		service:       NewService(client, t.TempDir()),
		internalDNSIP: func() netip.Addr { return netip.Addr{} },
		machineID:     func() string { return "host" },
	}
	_, err = s.CreateServiceContainer(t.Context(), &pb.CreateServiceContainerRequest{
		ServiceId:     strings.Repeat("a", 32),
		ServiceSpec:   data,
		ContainerName: "web-hook",
		ContainerType: pb.CreateServiceContainerRequest_PRE_DEPLOY,
	})
	require.NoError(t, err)

	config := client.Calls[0].Arguments.Get(1).(*container.Config)
	assert.ElementsMatch(t, []string{"ROLE=hook", "UNCLOUD_HOOK_PRE_DEPLOY=true", "UNCLOUD_MACHINE_ID=host"}, config.Env)
	assert.Equal(t, api.LabelHookPreDeploy, config.Labels[api.LabelHook])

	saved, err := os.ReadFile(s.service.specPath("hook"))
	require.NoError(t, err)
	want, err := json.Marshal(spec.SetDefaults())
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(saved))
}
