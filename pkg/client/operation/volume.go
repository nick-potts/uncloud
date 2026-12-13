package operation

import (
	"context"
	"fmt"

	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
)

// CreateVolumeOperation creates a volume on a specific machine.
type CreateVolumeOperation struct {
	VolumeSpec  api.VolumeSpec
	MachineID   string
	MachineName string
}

func (o *CreateVolumeOperation) Execute(ctx context.Context, cli Client) error {
	if o.VolumeSpec.Type != api.VolumeTypeVolume {
		return fmt.Errorf("invalid volume type: '%s', expected '%s'", o.VolumeSpec.Type, api.VolumeTypeVolume)
	}

	_, err := cli.CreateVolumeOnMachine(ctx, o.MachineID, o.MachineName, o.VolumeSpec.DockerCreateOptions())
	if err != nil {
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
