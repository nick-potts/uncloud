package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"

	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Client is a gRPC client for the Docker service that provides a similar interface to the Docker HTTP client.
// TODO: it doesn't seem there is much value in having this intermediate Docker client.
// Consider merging it into the main pkg/client.
type Client struct {
	GRPCClient pb.DockerClient
}

// NewClient creates a new Docker gRPC client with the provided gRPC connection.
func NewClient(conn grpc.ClientConnInterface) *Client {
	return &Client{GRPCClient: pb.NewDockerClient(conn)}
}

func dockerError(err error) error {
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("%w: %w", api.ErrNotFound, err)
	}
	return err
}

// StartContainer starts a container with the given ID and options.
func (c *Client) StartContainer(ctx context.Context, id string, opts container.StartOptions) error {
	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return fmt.Errorf("marshal options: %w", err)
	}

	_, err = c.GRPCClient.StartContainer(ctx, &pb.StartContainerRequest{
		Id:      id,
		Options: optsBytes,
	})
	return dockerError(err)
}

// StopContainer stops a container with the given ID and options.
func (c *Client) StopContainer(ctx context.Context, id string, opts container.StopOptions) error {
	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return fmt.Errorf("marshal options: %w", err)
	}

	_, err = c.GRPCClient.StopContainer(ctx, &pb.StopContainerRequest{
		Id:      id,
		Options: optsBytes,
	})
	return dockerError(err)
}

// PullOptions defines the options for pulling an image from a remote registry.
// This is a copy of image.PullOptions from the Docker API without the PrivilegeFunc field that is non-serialisable.
type PullOptions struct {
	All bool
	// RegistryAuth is the base64 encoded credentials for the registry.
	RegistryAuth string
	Platform     string
}

func (c *Client) PullImage(ctx context.Context, image string, opts PullOptions, progress func(jsonmessage.JSONMessage)) error {
	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return fmt.Errorf("marshal options: %w", err)
	}

	// Stop the RPC if Docker reports an error before the stream ends.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.GRPCClient.PullImage(ctx, &pb.PullImageRequest{Image: image, Options: optsBytes})
	if err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var jm jsonmessage.JSONMessage
		if err := json.Unmarshal(msg.Message, &jm); err != nil {
			return fmt.Errorf("unmarshal JSON message: %w", err)
		}
		if jm.Error != nil {
			return jm.Error
		}
		progress(jm)
	}
}

// CreateVolume creates a new volume with the given options.
func (c *Client) CreateVolume(ctx context.Context, opts volume.CreateOptions) (volume.Volume, error) {
	var vol volume.Volume

	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return vol, fmt.Errorf("marshal options: %w", err)
	}

	resp, err := c.GRPCClient.CreateVolume(ctx, &pb.CreateVolumeRequest{Options: optsBytes})
	if err != nil {
		return vol, err
	}

	if err = json.Unmarshal(resp.Volume, &vol); err != nil {
		return vol, fmt.Errorf("unmarshal volume: %w", err)
	}

	return vol, nil
}

func (c *Client) ListVolumes(ctx context.Context, opts volume.ListOptions) (volume.ListResponse, error) {
	var result volume.ListResponse
	data, err := json.Marshal(opts)
	if err != nil {
		return result, err
	}
	resp, err := c.GRPCClient.ListVolumes(ctx, &pb.ListVolumesRequest{Options: data})
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(resp.Response, &result)
	return result, err
}

// RemoveVolume removes a volume with the given ID.
func (c *Client) RemoveVolume(ctx context.Context, id string, force bool) error {
	_, err := c.GRPCClient.RemoveVolume(ctx, &pb.RemoveVolumeRequest{
		Id:    id,
		Force: force,
	})
	return dockerError(err)
}

func (c *Client) InspectServiceContainer(ctx context.Context, id string) (api.ServiceContainer, error) {
	var ctr api.ServiceContainer
	reply, err := c.GRPCClient.InspectServiceContainer(ctx, &pb.InspectContainerRequest{Id: id})
	if err != nil {
		return ctr, dockerError(err)
	}
	if err := json.Unmarshal(reply.Value, &ctr); err != nil || !complete(&ctr) {
		return ctr, status.Error(codes.DataLoss, "incomplete owner inspection")
	}
	return ctr, nil
}

func (c *Client) ListServiceContainers(ctx context.Context, names ...string) ([]api.ServiceContainer, error) {
	reply, err := c.GRPCClient.ListServiceContainers(ctx, &pb.ListServiceContainersRequest{ServiceNames: names})
	if err != nil {
		return nil, err
	}
	// Only an explicit empty array proves the owner has no matching services.
	var containers []api.ServiceContainer
	if err := json.Unmarshal(reply.Value, &containers); err != nil || containers == nil {
		return nil, status.Error(codes.DataLoss, "missing owner inventory")
	}
	for i := range containers {
		if !complete(&containers[i]) {
			return nil, status.Error(codes.DataLoss, "incomplete owner inspection")
		}
	}
	return containers, nil
}

func complete(ctr *api.ServiceContainer) bool {
	return ctr.ContainerJSONBase != nil && ctr.ID != "" && ctr.State != nil && ctr.Config != nil &&
		ctr.ServiceID() != "" && ctr.ServiceSpec.Name != ""
}

// RemoveServiceContainer stops (kills after grace period) and removes a service container with the given ID.
// A service container is a container that has been created with CreateServiceContainer.
func (c *Client) RemoveServiceContainer(ctx context.Context, id string, opts container.RemoveOptions) error {
	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return fmt.Errorf("marshal options: %w", err)
	}

	_, err = c.GRPCClient.RemoveServiceContainer(ctx, &pb.RemoveContainerRequest{
		Id:      id,
		Options: optsBytes,
	})
	return dockerError(err)
}
