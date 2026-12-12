package store

import (
	"testing"

	"encoding/json"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
)

func TestReplicaSharesOnlyDiscoveryAndRoutingFields(t *testing.T) {
	ctr := api.ServiceContainer{Container: api.Container{InspectResponse: container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "one", State: &container.State{Running: true}},
		Config: &container.Config{Image: "web:1", Env: []string{"private-env"}, Cmd: []string{"private-command"},
			Labels: map[string]string{api.LabelServiceID: "web-id", api.LabelServiceName: "web", "extra": "private-label"}},
	}}, ServiceSpec: api.ServiceSpec{
		Container: api.ContainerSpec{Env: api.EnvVars{"local": "private-spec"}},
		PreDeploy: &api.PreDeployHook{Command: []string{"private-hook"}, Env: api.EnvVars{"local": "private-hook-env"}},
	}}
	r := ctr.Replica()
	require.Equal(t, "one", r.ID)
	require.True(t, r.Healthy)
	require.Equal(t, "web", r.ServiceName)
	require.Equal(t, "web:1", r.Image)
	data, err := json.Marshal(r)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-")
	require.Equal(t, []string{"private-env"}, ctr.Config.Env)
	r.MachineID = "different"
	require.NoError(t, json.Unmarshal([]byte(`{"MachineID":"invented"}`), &r))
	require.Equal(t, "different", r.MachineID)
}
