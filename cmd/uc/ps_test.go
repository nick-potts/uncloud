package main

import (
	"encoding/json"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectContainers(t *testing.T) {
	containerData1 := map[string]interface{}{
		"Id":   "container1",
		"Name": "container-1",
		"Config": map[string]any{
			"Image": "image-1",
		},
		"State": map[string]any{
			"Status":     "running",
			"StartedAt":  "2023-01-01T12:00:00Z",
			"FinishedAt": "0001-01-01T00:00:00Z",
		},
		"NetworkSettings": map[string]any{
			"Networks": map[string]any{},
		},
	}
	containerJSON1, _ := json.Marshal(containerData1)

	containerData2 := map[string]any{
		"Id":   "container2",
		"Name": "container-2",
		"Config": map[string]any{
			"Image": "image-2",
		},
		"State": map[string]any{
			"Status":     "running",
			"StartedAt":  "2023-01-01T12:00:00Z",
			"FinishedAt": "0001-01-01T00:00:00Z",
		},
		"NetworkSettings": map[string]any{
			"Networks": map[string]any{},
		},
	}
	containerJSON2, _ := json.Marshal(containerData2)

	var a, b api.ServiceContainer
	require.NoError(t, json.Unmarshal(containerJSON1, &a))
	require.NoError(t, json.Unmarshal(containerJSON2, &b))
	containers, err := containerRows([]api.Result[[]api.ServiceContainer]{
		{Machine: &pb.MachineInfo{Name: "machine-1"}, Value: []api.ServiceContainer{a}},
		{Machine: &pb.MachineInfo{Name: "machine-2"}, Value: []api.ServiceContainer{b}},
	})
	require.NoError(t, err)
	assert.Len(t, containers, 2)
	for _, c := range containers {
		if c.id == "container1" {
			assert.Equal(t, "machine-1", c.machineName)
		} else if c.id == "container2" {
			assert.Equal(t, "machine-2", c.machineName)
		} else {
			t.Errorf("unexpected container id: %s", c.id)
		}
	}
}
