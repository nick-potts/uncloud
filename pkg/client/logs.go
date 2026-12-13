package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"

	"github.com/docker/docker/pkg/stringid"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc"
)

// ServiceLogs streams log entries from all service containers in chronological order based on timestamps.
// Keep in mind that perfect ordering of log events across multiple machines can't be guaranteed due to the
// imperfection of physical clocks or potential clock skew between machines.
// It uses a low watermark algorithm to ensure proper ordering across multiple machines.
// Heartbeat entries from the server advance the watermark to enable timely emission of buffered logs.
func (cli *Client) ServiceLogs(
	ctx context.Context, serviceNameOrID string, opts api.ServiceLogsOptions,
) (api.Service, <-chan api.ServiceLogEntry, error) {
	svc, err := cli.InspectService(ctx, serviceNameOrID)
	if err != nil {
		return svc, nil, fmt.Errorf("inspect service: %w", err)
	}

	containers := append(svc.Containers, svc.HookContainers...)
	if len(containers) == 0 {
		return svc, nil, fmt.Errorf("no containers found for service: %s", serviceNameOrID)
	}

	if len(opts.Containers) > 0 {
		selected := make(map[string]api.MachineServiceContainer, len(opts.Containers))
		for _, nameOrID := range opts.Containers {
			ctr, err := svc.FindContainer(nameOrID)
			if err != nil {
				return svc, nil, fmt.Errorf("find container '%s' in service '%s': %w",
					nameOrID, serviceNameOrID, err)
			}
			selected[ctr.Container.ID] = ctr
		}

		containers = slices.Collect(maps.Values(selected))
	}

	// A machine without a selected container may still be a valid cluster member.
	unmatched := make(map[string]bool, len(opts.Machines))
	for _, name := range opts.Machines {
		unmatched[name] = true
	}

	sources := make([]api.ServiceLogEntryMetadata, 0, len(containers))
	for _, ctr := range containers {
		if len(opts.Machines) > 0 && !slices.Contains(opts.Machines, ctr.MachineID) &&
			!slices.Contains(opts.Machines, ctr.MachineName) {
			continue
		}

		delete(unmatched, ctr.MachineID)
		delete(unmatched, ctr.MachineName)

		machineName := ctr.MachineName
		if machineName == "" {
			machineName = ctr.MachineID
		}

		sources = append(sources, api.ServiceLogEntryMetadata{
			ServiceID:   svc.ID,
			ServiceName: svc.Name,
			ContainerID: ctr.Container.ID,
			MachineID:   ctr.MachineID,
			MachineName: machineName,
			Hook:        ctr.Container.Config.Labels[api.LabelHook],
		})
	}
	if len(unmatched) > 0 {
		if _, err := cli.ListMachines(ctx, opts.Machines); err != nil {
			return svc, nil, fmt.Errorf("list machines: %w", err)
		}
	}
	if len(sources) == 0 {
		return svc, nil, errors.New("no service containers found on the specified machine(s)")
	}

	logs, err := cli.mergeLogs(ctx, sources, opts)
	return svc, logs, err
}

// ContainerLogs streams log entries from a single container on a specified machine.
func (cli *Client) ContainerLogs(
	ctx context.Context, machineNameOrID string, containerID string, opts api.ServiceLogsOptions,
) (<-chan api.LogEntry, error) {
	target := MachineContext(ctx, machineNameOrID)
	stream, err := cli.Docker.GRPCClient.ContainerLogs(target, logsRequest(containerID, opts))
	if err != nil {
		return nil, err
	}
	ch := make(chan api.LogEntry)
	go func() {
		defer close(ch)
		for entry := range logEntries(stream, api.ServiceLogEntryMetadata{}) {
			select {
			case ch <- entry.LogEntry:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// MachineLogs streams logs for the given system service across one or more machines in
// chronological order based on timestamps. If opts.Machines is empty, logs are streamed from all
// machines in the cluster.
func (cli *Client) MachineLogs(
	ctx context.Context, service string, opts api.ServiceLogsOptions,
) (<-chan api.ServiceLogEntry, error) {
	machines, err := cli.ListMachines(ctx, opts.Machines)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	if len(machines) == 0 {
		return nil, errors.New("no machines found")
	}

	sources := make([]api.ServiceLogEntryMetadata, 0, len(machines))
	for _, m := range machines {
		sources = append(sources, api.ServiceLogEntryMetadata{
			ServiceID:   service,
			ServiceName: service,
			MachineID:   m.Machine.Id,
			MachineName: m.Machine.Name,
		})
	}
	return cli.mergeLogs(ctx, sources, opts)
}

func (cli *Client) mergeLogs(
	ctx context.Context, sources []api.ServiceLogEntryMetadata, opts api.ServiceLogsOptions,
) (<-chan api.ServiceLogEntry, error) {
	ctx, cancel := context.WithCancel(ctx)
	merger := LogMerger{opts: DefaultLogMergerOptions}
	for _, source := range sources {
		target := MachineContext(ctx, source.MachineID)
		var stream grpc.ServerStreamingClient[pb.LogEntry]
		var err error
		if source.ContainerID != "" {
			stream, err = cli.Docker.GRPCClient.ContainerLogs(target, logsRequest(source.ContainerID, opts))
			if err != nil {
				cancel()
				return nil, fmt.Errorf("stream logs from service container '%s' on machine '%s': %w",
					stringid.TruncateID(source.ContainerID), source.MachineName, err)
			}
		} else {
			stream, err = cli.MachineClient.MachineLogs(target, logsRequest(source.ServiceName, opts))
			if err != nil {
				cancel()
				return nil, fmt.Errorf("stream logs from system service '%s' on machine '%s': %w",
					source.ServiceName, source.MachineName, err)
			}
		}
		merger.streams = append(merger.streams, logEntries(stream, source))
	}

	out := make(chan api.ServiceLogEntry)
	go func() {
		defer cancel()
		merger.run(ctx, out)
	}()
	return out, nil
}

func logsRequest(id string, opts api.ServiceLogsOptions) *pb.LogsRequest {
	tail := opts.Tail
	if !opts.Follow && tail == 0 {
		tail = -1
	}
	return &pb.LogsRequest{Id: id, Follow: opts.Follow, Tail: int32(tail), Since: opts.Since, Until: opts.Until}
}

func logEntries(
	stream grpc.ServerStreamingClient[pb.LogEntry], source api.ServiceLogEntryMetadata,
) iter.Seq[api.ServiceLogEntry] {
	return func(yield func(api.ServiceLogEntry) bool) {
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				yield(api.ServiceLogEntry{Metadata: source, LogEntry: api.LogEntry{Err: err}})
				return
			}
			entry := api.LogEntry{
				Stream:    api.LogStreamTypeFromProto(msg.Stream),
				Message:   msg.Message,
				Timestamp: msg.Timestamp.AsTime(),
			}
			if !yield(api.ServiceLogEntry{Metadata: source, LogEntry: entry}) {
				return
			}
		}
	}
}
