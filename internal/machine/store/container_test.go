package store

import (
	"encoding/json"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
)

func TestReplicaSharesOnlyDiscoveryAndRoutingFields(t *testing.T) {
	inspect := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:    "one",
			State: &container.State{Running: true},
		},
		Config: &container.Config{
			Image: "web:1",
			Env:   []string{"private-env"},
			Cmd:   []string{"private-command"},
			Labels: map[string]string{
				api.LabelServiceID:   "web-id",
				api.LabelServiceName: "web",
				"extra":              "private-label",
			},
		},
	}
	ctr := api.ServiceContainer{
		Container: api.Container{InspectResponse: inspect},
		ServiceSpec: api.ServiceSpec{
			Container: api.ContainerSpec{Env: api.EnvVars{"local": "private-spec"}},
			PreDeploy: &api.PreDeployHook{
				Command: []string{"private-hook"},
				Env:     api.EnvVars{"local": "private-hook-env"},
			},
		},
	}

	replica := ctr.Replica()
	require.Equal(t, "one", replica.ID)
	require.True(t, replica.Healthy)
	require.Equal(t, "web", replica.ServiceName)
	require.Equal(t, "web:1", replica.Image)

	data, err := json.Marshal(replica)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-")
	require.Equal(t, []string{"private-env"}, ctr.Config.Env)

	replica.MachineID = "different"
	require.NoError(t, json.Unmarshal([]byte(`{"MachineID":"invented"}`), &replica))
	require.Equal(t, "different", replica.MachineID)
}
