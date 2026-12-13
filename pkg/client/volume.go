package client

import (
	"context"
	"fmt"

	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/volume"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
)

// CreateVolume creates a new volume on the specified machine.
func (cli *Client) CreateVolume(
	ctx context.Context, machineNameOrID string, opts volume.CreateOptions,
) (api.MachineVolume, error) {
	return cli.CreateVolumeOnMachine(ctx, machineNameOrID, "", opts)
}

// CreateVolumeOnMachine uses a selected machine's ID and display name.
// Without a display name it resolves the machine by name or ID.
func (cli *Client) CreateVolumeOnMachine(
	ctx context.Context, machineID, machineName string, opts volume.CreateOptions,
) (api.MachineVolume, error) {
	var resp api.MachineVolume

	if opts.Name == "" {
		return resp, fmt.Errorf("volume name is required (anonymous volumes are not supported)")
	}

	if machineName == "" {
		machine, err := cli.InspectMachine(ctx, machineID)
		if err != nil {
			return resp, fmt.Errorf("inspect machine '%s': %w", machineID, err)
		}
		machineID, machineName = machine.Machine.Id, machine.Machine.Name
	}
	ctx = MachineContext(ctx, machineID)

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.VolumeEventID(opts.Name, machineName)
	pw.Event(progress.CreatingEvent(eventID))

	vol, err := cli.Docker.CreateVolume(ctx, opts)
	if err != nil {
		return resp, err
	}

	resp = api.MachineVolume{
		MachineID:   machineID,
		MachineName: machineName,
		Volume:      vol,
	}
	pw.Event(progress.CreatedEvent(eventID))

	return resp, nil
}

// ListVolumes returns a list of all volumes on the cluster machines that match the filter.
func (cli *Client) ListVolumes(ctx context.Context, filter *api.VolumeFilter) ([]api.MachineVolume, error) {
	// Broadcast the volume list request to the specified machines in the filter or all machines if filter is nil.
	var targets []string
	if filter != nil {
		targets = filter.Machines
	}

	machineVolumes, err := onMachines(ctx, cli, targets, func(ctx context.Context) (volume.ListResponse, error) {
		return cli.Docker.ListVolumes(ctx, volume.ListOptions{})
	})
	if err != nil {
		return nil, err
	}

	var volumes []api.MachineVolume
	// Process responses from all machines.
	for _, mv := range machineVolumes {
		if err := mv.Err; err != nil {
			// TODO: return failed machines in the response.
			tui.PrintWarning(fmt.Sprintf("failed to list volumes on machine '%s': %s", mv.Machine.Name,
				err))
			continue
		}

		for _, vol := range mv.Value.Volumes {
			volumes = append(volumes, api.MachineVolume{
				MachineID:   mv.Machine.Id,
				MachineName: mv.Machine.Name,
				Volume:      *vol,
			})
		}
	}

	// Filter volumes based on the provided filter criteria.
	if filter != nil {
		var filteredVolumes []api.MachineVolume
		for _, vol := range volumes {
			if vol.MatchesFilter(filter) {
				filteredVolumes = append(filteredVolumes, vol)
			}
		}
		volumes = filteredVolumes
	}

	return volumes, nil
}

// RemoveVolume removes a volume from the specified machine.
func (cli *Client) RemoveVolume(ctx context.Context, machineNameOrID, volumeName string, force bool) error {
	machine, err := cli.InspectMachine(ctx, machineNameOrID)
	if err != nil {
		return fmt.Errorf("inspect machine '%s': %w", machineNameOrID, err)
	}
	return cli.RemoveMachineVolume(ctx, api.MachineVolume{
		MachineID:   machine.Machine.Id,
		MachineName: machine.Machine.Name,
		Volume:      volume.Volume{Name: volumeName},
	}, force)
}

// RemoveMachineVolume removes a volume returned by ListVolumes from its owner.
func (cli *Client) RemoveMachineVolume(ctx context.Context, vol api.MachineVolume, force bool) error {
	ctx = MachineContext(ctx, vol.MachineID)

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.VolumeEventID(vol.Volume.Name, vol.MachineName)
	pw.Event(progress.RemovingEvent(eventID))

	if err := cli.Docker.RemoveVolume(ctx, vol.Volume.Name, force); err != nil {
		return err
	}
	pw.Event(progress.RemovedEvent(eventID))

	return nil
}
