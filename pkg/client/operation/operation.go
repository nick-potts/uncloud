package operation

import (
	"context"
	"strings"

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
	api.VolumeClient
	SetCaddyIngress(ctx context.Context, ids []string) error
	DrainBackend(ctx context.Context, oldID string, replacement api.MachineServiceContainer, proxies []string) error
}

// SetCaddyIngress grants certificate access to the planned Caddy machines.
type SetCaddyIngress struct {
	MachineIDs   []string
	MachineNames []string
}

func (op *SetCaddyIngress) Execute(ctx context.Context, cli Client) error {
	return cli.SetCaddyIngress(ctx, op.MachineIDs)
}

func (op *SetCaddyIngress) Format() string {
	if len(op.MachineIDs) == 0 {
		return "revoke access to shared HTTPS certificates"
	}
	return "share HTTPS certificates and keys with " + strings.Join(op.MachineNames, ", ")
}
