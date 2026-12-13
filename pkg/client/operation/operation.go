package operation

import (
	"context"

	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/pkg/api"
)

// Operation represents a single operation in the cluster that can be executed.
// Operations can be composed to form complex workflows (plans).
type Operation interface {
	// Execute performs the operation using the provided client.
	Execute(ctx context.Context, cli Client) error
	// Format returns a human-readable representation of the operation.
	Format() string
}

// Client defines the interface required to execute cluster operations.
type Client interface {
	api.ContainerClient
	CreateVolumeOnMachine(ctx context.Context, machineID, machineName string, opts volume.CreateOptions) (api.MachineVolume, error)
	DrainBackend(ctx context.Context, oldID string, replacement api.MachineServiceContainer, proxies []string) error
}
