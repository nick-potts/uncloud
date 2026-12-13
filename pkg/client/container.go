package client

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/psviderski/uncloud/api/pb"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/internal/docker"
	machinedocker "github.com/psviderski/uncloud/internal/machine/docker"
	"github.com/psviderski/uncloud/internal/secret"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type containerOwner struct {
	*Client
	machineID   string
	machineName string
	serviceName string
}

// OnMachine sends container operations to the machine selected by the deployment plan.
// The machine and service names are only used to display progress.
func (cli *Client) OnMachine(machineID, machineName, serviceName string) api.ContainerOperations {
	return containerOwner{
		Client:      cli,
		machineID:   machineID,
		machineName: machineName,
		serviceName: serviceName,
	}
}

func (cli containerOwner) CreateContainer(
	ctx context.Context, serviceID string, spec api.ServiceSpec,
) (api.CreateContainerResponse, error) {
	return cli.createServiceContainerWithPull(ctx, serviceID, spec, pb.CreateServiceContainerRequest_SERVICE)
}

func (cli containerOwner) CreatePreDeployHookContainer(
	ctx context.Context, serviceID string, spec api.ServiceSpec,
) (api.CreateContainerResponse, error) {
	return cli.createServiceContainerWithPull(ctx, serviceID, spec, pb.CreateServiceContainerRequest_PRE_DEPLOY)
}

// createServiceContainerWithPull creates a regular or deployment hook container for the service
// on the specified machine, pulling the image if needed.
func (cli containerOwner) createServiceContainerWithPull(
	ctx context.Context,
	serviceID string,
	spec api.ServiceSpec,
	containerType pb.CreateServiceContainerRequest_ContainerType,
) (api.CreateContainerResponse, error) {
	var resp api.CreateContainerResponse

	spec = spec.SetDefaults()
	if err := spec.Validate(); err != nil {
		return resp, fmt.Errorf("invalid service spec: %w", err)
	}

	suffix, err := secret.RandomAlphaNumeric(4)
	if err != nil {
		return resp, fmt.Errorf("generate random suffix: %w", err)
	}

	containerName := fmt.Sprintf("%s-%s", spec.Name, suffix)
	if containerType == pb.CreateServiceContainerRequest_PRE_DEPLOY {
		containerName = fmt.Sprintf("%s-%s-%s", spec.Name, api.LabelHookPreDeploy, suffix)
	}
	resp.Name = containerName

	ctx = MachineContext(ctx, cli.machineID)

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.NewContainerEventID(ctx, containerName, cli.machineName)
	pw.Event(progress.CreatingEvent(eventID))

	if spec.Container.PullPolicy == api.PullPolicyAlways {
		if err = cli.pullImageWithProgress(ctx, spec.Container.Image, cli.machineName, eventID); err != nil {
			return resp, err
		}
	}

	specBytes, err := json.Marshal(spec)
	if err != nil {
		return resp, fmt.Errorf("marshal service spec: %w", err)
	}
	req := &pb.CreateServiceContainerRequest{
		ServiceId:     serviceID,
		ServiceSpec:   specBytes,
		ContainerName: containerName,
		ContainerType: containerType,
	}

	grpcResp, err := cli.Docker.GRPCClient.CreateServiceContainer(ctx, req)
	if err != nil {
		switch spec.Container.PullPolicy {
		case api.PullPolicyAlways, api.PullPolicyNever:
			return resp, err
		case api.PullPolicyMissing:
		default:
			return resp, fmt.Errorf("unsupported pull policy: '%s'", spec.Container.PullPolicy)
		}

		// NotFound (No such image) error is expected if the image is missing.
		if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "No such image") {
			return resp, err
		}

		// Pull the missing image and create the container again.
		if err = cli.pullImageWithProgress(ctx, spec.Container.Image, cli.machineName, eventID); err != nil {
			return resp, err
		}
		if grpcResp, err = cli.Docker.GRPCClient.CreateServiceContainer(ctx, req); err != nil {
			return resp, err
		}
	}

	if err = json.Unmarshal(grpcResp.Response, &resp.CreateResponse); err != nil {
		return resp, fmt.Errorf("unmarshal gRPC response: %w", err)
	}
	pw.Event(progress.CreatedEvent(eventID))

	return resp, nil
}

func (cli *Client) pullImageWithProgress(ctx context.Context, image, machineName, parentEventID string) error {
	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.ImageEventID(image, machineName)
	pw.Event(progress.Event{
		ID:         eventID,
		ParentID:   parentEventID,
		Status:     progress.Working,
		StatusText: "Pulling",
	})

	opts := machinedocker.PullOptions{}
	// Try to retrieve the authentication token for the image from the default local Docker config file.
	if encodedAuth, err := docker.RetrieveLocalDockerRegistryAuth(image); err == nil {
		// If RegistryAuth is empty, Uncloud daemon will try to retrieve the credentials from its own Docker config.
		opts.RegistryAuth = encodedAuth
	}

	err := cli.Docker.PullImage(ctx, image, opts, func(msg jsonmessage.JSONMessage) {
		if e := toPullProgressEvent(msg); e != nil {
			e.ID = fmt.Sprintf("%s on %s", e.ID, machineName)
			e.ParentID = eventID
			pw.Event(*e)
		}
	})
	if err != nil {
		message := status.Convert(err).Message()
		pw.Event(progress.Event{
			ID:         eventID,
			ParentID:   parentEventID,
			Text:       "Error",
			Status:     progress.Error,
			StatusText: message,
		})
		return fmt.Errorf("pull image: %s", message)
	}
	pw.Event(progress.Event{
		ID:         eventID,
		ParentID:   parentEventID,
		Status:     progress.Done,
		StatusText: "Pulled",
	})

	return nil
}

// toPullProgressEvent converts a JSON progress message from the Docker API to a progress event.
// It's based on toPullProgressEvent from Docker Compose.
func toPullProgressEvent(jm jsonmessage.JSONMessage) *progress.Event {
	if jm.ID == "" || jm.Progress == nil {
		return nil
	}

	var (
		total   int64
		percent int
		current int64
	)
	text := jm.Progress.String()
	stat := progress.Working

	switch jm.Status {
	case "Preparing", "Waiting", "Pulling fs layer":
		percent = 0
	case "Downloading", "Extracting", "Verifying Checksum":
		current = jm.Progress.Current
		total = jm.Progress.Total
		if jm.Progress.Total > 0 {
			percent = int(jm.Progress.Current * 100 / jm.Progress.Total)
		}
	case "Download complete", "Already exists", "Pull complete":
		stat = progress.Done
		percent = 100
	}

	if strings.Contains(jm.Status, "Image is up to date") ||
		strings.Contains(jm.Status, "Downloaded newer image") {
		stat = progress.Done
		percent = 100
	}

	return &progress.Event{
		ID:         jm.ID,
		Current:    current,
		Total:      total,
		Percent:    percent,
		Text:       jm.Status,
		Status:     stat,
		StatusText: text,
	}
}

func (cli containerOwner) InspectContainer(ctx context.Context, id string) (api.MachineServiceContainer, error) {
	ctr, err := cli.Docker.InspectServiceContainer(MachineContext(ctx, cli.machineID), id)
	return api.MachineServiceContainer{
		MachineID:   cli.machineID,
		MachineName: cli.machineName,
		Container:   ctr,
	}, err
}

func (cli containerOwner) target(ctx context.Context, id string) (context.Context, string) {
	eventID := cliprogress.ContainerEventID(ctx, cli.serviceName, id, cli.machineName)
	return MachineContext(ctx, cli.machineID), eventID
}

func (cli containerOwner) StartContainer(ctx context.Context, id string) error {
	ctx, event := cli.target(ctx, id)
	pw := progress.ContextWriter(ctx)
	pw.Event(progress.StartingEvent(event))
	if err := cli.Docker.StartContainer(ctx, id, container.StartOptions{}); err != nil {
		return err
	}
	pw.Event(progress.StartedEvent(event))
	return nil
}

func (cli containerOwner) StopContainer(ctx context.Context, id string, opts container.StopOptions) error {
	ctx, event := cli.target(ctx, id)
	pw := progress.ContextWriter(ctx)
	pw.Event(progress.StoppingEvent(event))
	conn, err := cli.conn.machine(ctx)
	if err != nil {
		return err
	}
	if err := conn.engine.ContainerStop(ctx, id, opts); err != nil {
		return engineError(err)
	}
	pw.Event(progress.StoppedEvent(event))
	return nil
}

func (cli containerOwner) RemoveContainer(ctx context.Context, id string, opts container.RemoveOptions) error {
	ctx, event := cli.target(ctx, id)
	pw := progress.ContextWriter(ctx)
	pw.Event(progress.RemovingEvent(event))
	if err := cli.Docker.RemoveServiceContainer(ctx, id, opts); err != nil {
		return err
	}
	pw.Event(progress.RemovedEvent(event))
	return nil
}

func (cli containerOwner) UpdateContainer(ctx context.Context, id string, opts api.UpdateContainerOptions) error {
	ctx, event := cli.target(ctx, id)
	req := &pb.UpdateServiceContainerRequest{
		Id:                id,
		Cpu:               opts.CPU,
		Memory:            opts.Memory,
		MemoryReservation: opts.MemoryReservation,
	}
	if opts.ServiceLabels != nil {
		req.ServiceLabels = &pb.Labels{Labels: *opts.ServiceLabels}
	}

	pw := progress.ContextWriter(ctx)
	pw.Event(progress.NewEvent(event, progress.Working, "Updating"))
	if _, err := cli.Docker.GRPCClient.UpdateServiceContainer(ctx, req); err != nil {
		pw.Event(progress.ErrorEvent(event))
		if status.Code(err) == codes.NotFound {
			return api.ErrNotFound
		}
		return err
	}
	pw.Event(progress.NewEvent(event, progress.Done, "Updated"))

	return nil
}

// ExecContainer executes a command in a container within the service.
// If containerNameOrID is empty, the first container in the service will be used.
func (cli *Client) ExecContainer(
	ctx context.Context, serviceNameOrID, containerNameOrID string, execOpts api.ExecOptions,
) (int, error) {
	service, err := cli.InspectService(ctx, serviceNameOrID)
	if err != nil {
		return -1, fmt.Errorf("inspect service: %w", err)
	}
	var ctr api.MachineServiceContainer
	if containerNameOrID != "" {
		ctr, err = service.FindContainer(containerNameOrID)
		if err != nil {
			return -1, fmt.Errorf("inspect container: %w", err)
		}
	} else if len(service.Containers) > 0 {
		ctr = service.Containers[0]
	} else {
		return -1, fmt.Errorf("no containers found in service %s", serviceNameOrID)
	}

	conn, err := cli.conn.machine(MachineContext(ctx, ctr.MachineID))
	if err != nil {
		return -1, err
	}
	exitCode, err := conn.exec(ctx, ctr.Container.ID, execOpts)
	if err != nil {
		return exitCode, fmt.Errorf("exec in container %s: %w", ctr.Container.Name, err)
	}

	return exitCode, nil
}

// WaitForExit returns the exit code of a one-shot container on its owner.
func (cli containerOwner) WaitForExit(ctx context.Context, id string) (int64, error) {
	exit, err := cli.Docker.GRPCClient.WaitForExit(MachineContext(ctx, cli.machineID), wrapperspb.String(id))
	if err != nil {
		return 0, err
	}
	return exit.Value, nil
}

// WaitContainerHealthy asks the owner to observe Docker until the deployment can advance.
func (cli containerOwner) WaitContainerHealthy(
	ctx context.Context, id string, opts api.WaitContainerHealthyOptions,
) error {
	ctx, event := cli.target(ctx, id)
	monitor := api.DefaultHealthMonitorPeriod
	if opts.MonitorPeriod != nil {
		monitor = *opts.MonitorPeriod
	}

	pw := progress.ContextWriter(ctx)
	pw.Event(progress.NewEvent(event, progress.Working, "Monitoring"))
	_, err := cli.Docker.GRPCClient.WaitHealthy(ctx, &pb.HealthRequest{
		Id:           id,
		MonitorNanos: int64(monitor),
	})
	if err != nil {
		pw.Event(progress.ErrorMessageEvent(event, err.Error()))
		return err
	}
	pw.Event(progress.Healthy(event))

	return nil
}
