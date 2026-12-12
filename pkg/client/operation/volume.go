package operation

import (
	"context"
	"fmt"

	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
)

// CreateVolumeOperation creates a volume on a specific machine.
type CreateVolumeOperation struct {
	VolumeSpec api.VolumeSpec
	MachineID  string
	// MachineName is used for formatting the operation as part of the deployment plan.
	MachineName string
}

func (o *CreateVolumeOperation) Execute(ctx context.Context, cli Client) error {
	if o.VolumeSpec.Type != api.VolumeTypeVolume {
		return fmt.Errorf("invalid volume type: '%s', expected '%s'", o.VolumeSpec.Type, api.VolumeTypeVolume)
	}

	if _, err := cli.CreateVolume(ctx, o.MachineID, o.VolumeSpec.DockerCreateOptions()); err != nil {
		return fmt.Errorf("create volume: %w", err)
	}

	return nil
}

func (o *CreateVolumeOperation) Format() string {
	return fmt.Sprintf("%s create volume %s %s %s",
		tui.BoldGreen.Render("+"),
		tui.NameStyle.Render(o.VolumeSpec.DockerVolumeName()),
		tui.Faint.Render("on"),
		o.MachineName)
}
