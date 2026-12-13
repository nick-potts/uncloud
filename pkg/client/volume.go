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
	var resp api.MachineVolume

	if opts.Name == "" {
		return resp, fmt.Errorf("volume name is required (anonymous volumes are not supported)")
	}

	machine, err := cli.InspectMachine(ctx, machineNameOrID)
	if err != nil {
		return resp, fmt.Errorf("inspect machine '%s': %w", machineNameOrID, err)
	}
	ctx = MachineContext(ctx, machine.Machine.Id)

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.VolumeEventID(opts.Name, machine.Machine.Name)
	pw.Event(progress.CreatingEvent(eventID))

	vol, err := cli.Docker.CreateVolume(ctx, opts)
	if err != nil {
		return resp, err
	}

	resp = api.MachineVolume{
		MachineID:   machine.Machine.Id,
		MachineName: machine.Machine.Name,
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
		conn, err := cli.conn.machine(ctx)
		if err != nil {
			return volume.ListResponse{}, err
		}
		return conn.engine.VolumeList(ctx, volume.ListOptions{})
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
	ctx = MachineContext(ctx, machine.Machine.Id)

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.VolumeEventID(volumeName, machine.Machine.Name)
	pw.Event(progress.RemovingEvent(eventID))

	conn, err := cli.conn.machine(ctx)
	if err != nil {
		return err
	}
	if err = conn.engine.VolumeRemove(ctx, volumeName, force); err != nil {
		return engineError(err)
	}
	pw.Event(progress.RemovedEvent(eventID))

	return nil
}
