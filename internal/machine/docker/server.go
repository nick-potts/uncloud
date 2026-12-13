package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	content "github.com/containerd/containerd/api/services/content/v1"
	"github.com/containerd/errdefs"
	dockercommand "github.com/docker/cli/cli/command"
	dockerconfig "github.com/docker/cli/cli/config"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	"github.com/docker/go-units"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/dns"
	"github.com/psviderski/uncloud/internal/secret"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

var fullDockerIDRegex = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Server implements the gRPC Docker service that proxies requests to the Docker daemon.
type Server struct {
	pb.UnimplementedDockerServer
	client  client.APIClient
	service *Service
	// internalDNSIP is a function that returns the IP address of the internal DNS server. It may return an empty
	// address if the address is unknown (e.g. when the machine is not initialised yet).
	internalDNSIP func() netip.Addr
	// machineID is a function that returns the machine ID. It may return an empty string if the machine
	// is not initialised yet.
	machineID func() string
	// networkReady is a function that returns true if the Docker network is ready for containers.
	networkReady func() bool
	// waitForNetworkReady is a function that waits for the Docker network to be ready for containers.
	waitForNetworkReady func(ctx context.Context) error
}

type ServerOptions struct {
	// TODO: verify if we still need the network readiness checks as the cluster controller ensures the network
	//  is ready before starting the network API server. It may still be needed when communicating with the local
	//  API server but in this case we should probably fail until the cluster is initialised.
	NetworkReady        func() bool
	WaitForNetworkReady func(ctx context.Context) error
}

// NewServer creates a new Docker gRPC server with the provided Docker service.
func NewServer(service *Service, internalDNSIP func() netip.Addr, machineID func() string, opts ServerOptions) *Server {
	s := &Server{
		client:        service.Client,
		service:       service,
		internalDNSIP: internalDNSIP,
		machineID:     machineID,
	}

	s.networkReady = opts.NetworkReady
	s.waitForNetworkReady = opts.WaitForNetworkReady

	return s
}

// List callers initialize Filters before decoding because Docker's Args.UnmarshalJSON
// uses a value receiver and can only populate an existing map.
func decodeOptions(data []byte, opts any) error {
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, opts); err != nil {
		return status.Errorf(codes.InvalidArgument, "unmarshal options: %v", err)
	}
	return nil
}

func dockerStatus(err error) error {
	if errdefs.IsNotFound(err) {
		return status.Error(codes.NotFound, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

// StartContainer starts a container with the given ID and options.
func (s *Server) StartContainer(ctx context.Context, req *pb.StartContainerRequest) (*emptypb.Empty, error) {
	// Wait for Docker network to be ready before starting the container
	if s.waitForNetworkReady != nil {
		if err := s.waitForNetworkReady(ctx); err != nil {
			return nil, status.Errorf(codes.Unavailable, "Docker network not ready: %v", err)
		}
	} else if s.networkReady != nil && !s.networkReady() {
		return nil, status.Errorf(codes.Unavailable, "Docker network not ready")
	}

	var opts container.StartOptions
	if err := decodeOptions(req.Options, &opts); err != nil {
		return nil, err
	}

	if err := s.client.ContainerStart(ctx, req.Id, opts); err != nil {
		return nil, dockerStatus(err)
	}

	return &emptypb.Empty{}, nil
}

// StopContainer stops a container with the given ID and options.
func (s *Server) StopContainer(ctx context.Context, req *pb.StopContainerRequest) (*emptypb.Empty, error) {
	var opts container.StopOptions
	if err := decodeOptions(req.Options, &opts); err != nil {
		return nil, err
	}

	if err := s.client.ContainerStop(ctx, req.Id, opts); err != nil {
		return nil, dockerStatus(err)
	}

	return &emptypb.Empty{}, nil
}

func (s *Server) PullImage(req *pb.PullImageRequest, stream grpc.ServerStreamingServer[pb.JSONMessage]) error {
	ctx := stream.Context()

	var opts image.PullOptions
	if err := decodeOptions(req.Options, &opts); err != nil {
		return err
	}

	if opts.RegistryAuth == "" {
		// Try to retrieve the authentication token for the image from the default local Docker config file.
		dockerConfig := dockerconfig.LoadDefaultConfigFile(os.Stderr)
		if encodedAuth, err := dockercommand.RetrieveAuthTokenFromImage(dockerConfig, req.Image); err == nil {
			opts.RegistryAuth = encodedAuth
		}
	}

	respBody, err := s.client.ImagePull(ctx, req.Image, opts)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	defer respBody.Close()

	decoder := json.NewDecoder(respBody)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return status.Errorf(codes.Internal, "decode image pull message: %v", err)
		}
		if err := stream.Send(&pb.JSONMessage{Message: raw}); err != nil {
			return err
		}
	}
}

// RemoveImage removes an image while protecting names used by containers, even when force is requested.
func (s *Server) RemoveImage(ctx context.Context, req *pb.RemoveImageRequest) (*pb.RemoveImageResponse, error) {
	opts := image.RemoveOptions{Force: req.Force, PruneChildren: req.PruneChildren}
	for _, platform := range req.Platforms {
		opts.Platforms = append(opts.Platforms, ocispec.Platform{
			Architecture: platform.Architecture,
			OS:           platform.Os,
			OSVersion:    platform.OsVersion,
			OSFeatures:   platform.OsFeatures,
			Variant:      platform.Variant,
		})
	}

	removals, err := s.service.RemoveImage(ctx, req.Id, opts)
	if err != nil {
		switch {
		case errdefs.IsNotFound(err):
			return nil, status.Error(codes.NotFound, err.Error())
		case errdefs.IsConflict(err):
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		case errdefs.IsInvalidArgument(err):
			return nil, status.Error(codes.InvalidArgument, err.Error())
		default:
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	result := &pb.RemoveImageResponse{}
	for _, removal := range removals {
		result.Results = append(result.Results, &pb.ImageRemoval{Deleted: removal.Deleted, Untagged: removal.Untagged})
	}

	return result, nil
}

// ListImages returns a list of all images matching the filter and indicates whether Docker is using the containerd
// image store.
func (s *Server) ListImages(ctx context.Context, req *pb.ListImagesRequest) (*pb.ListImagesResponse, error) {
	opts := image.ListOptions{Filters: filters.NewArgs()}
	if err := decodeOptions(req.Options, &opts); err != nil {
		return nil, err
	}

	images, err := s.service.ListImages(ctx, opts)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	machineImages := pb.ListImagesResponse{
		ContainerdStore: images.ContainerdStore,
	}
	if len(images.Images) > 0 {
		if machineImages.Images, err = json.Marshal(images.Images); err != nil {
			return nil, status.Errorf(codes.Internal, "marshal Docker images: %v", err)
		}
	}

	return &machineImages, nil
}

// CreateVolume creates a new volume with the given options.
func (s *Server) CreateVolume(ctx context.Context, req *pb.CreateVolumeRequest) (*pb.CreateVolumeResponse, error) {
	var opts volume.CreateOptions
	if err := json.Unmarshal(req.Options, &opts); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "unmarshal options: %v", err)
	}

	// Always add the managed label to the volume to indicate that it is managed by Uncloud.
	if opts.Labels == nil {
		opts.Labels = make(map[string]string)
	}
	opts.Labels[api.LabelManaged] = ""

	vol, err := s.client.VolumeCreate(ctx, opts)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	volBytes, err := json.Marshal(vol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal volume: %v", err)
	}

	return &pb.CreateVolumeResponse{Volume: volBytes}, nil
}

// ListVolumes returns a list of all volumes matching the filter.
func (s *Server) ListVolumes(ctx context.Context, req *pb.ListVolumesRequest) (*pb.ListVolumesResponse, error) {
	opts := volume.ListOptions{Filters: filters.NewArgs()}
	if err := decodeOptions(req.Options, &opts); err != nil {
		return nil, err
	}

	resp, err := s.client.VolumeList(ctx, opts)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	respBytes, err := json.Marshal(resp)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal response: %v", err)
	}

	return &pb.ListVolumesResponse{Response: respBytes}, nil
}

// RemoveVolume removes a volume with the given ID.
func (s *Server) RemoveVolume(ctx context.Context, req *pb.RemoveVolumeRequest) (*emptypb.Empty, error) {
	if err := s.client.VolumeRemove(ctx, req.Id, req.Force); err != nil {
		return nil, dockerStatus(err)
	}

	return &emptypb.Empty{}, nil
}

// CreateServiceContainer creates a new container for the service with the given specifications.
func (s *Server) CreateServiceContainer(
	ctx context.Context, req *pb.CreateServiceContainerRequest,
) (*pb.CreateContainerResponse, error) {
	if !api.ValidateServiceID(req.ServiceId) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid service ID: '%s'", req.ServiceId)
	}

	var desiredSpec api.ServiceSpec
	if err := json.Unmarshal(req.ServiceSpec, &desiredSpec); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "unmarshal service spec: %v", err)
	}
	desiredSpec = desiredSpec.SetDefaults()
	if err := desiredSpec.Validate(); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid service spec: %v", err)
	}

	containerName := req.ContainerName
	if containerName == "" {
		suffix, err := secret.RandomAlphaNumeric(4)
		if err != nil {
			return nil, fmt.Errorf("generate random suffix: %w", err)
		}
		containerName = fmt.Sprintf("%s-%s", desiredSpec.Name, suffix)
	}

	spec, err := desiredSpec.RenderRuntimeTemplates(api.RuntimeTemplateContext{
		DataDir:   s.service.dataDir,
		Container: api.RuntimeTemplateContainerContext{Name: containerName},
	})
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "render runtime templates: %v", err)
	}

	// Rendering cloned the container maps, so runtime overrides stay out of the saved spec.
	envVars := spec.Container.Env
	if envVars == nil {
		envVars = make(api.EnvVars)
	}

	// Inject the machine ID if available
	if s.machineID != nil {
		if machineID := s.machineID(); machineID != "" {
			envVars["UNCLOUD_MACHINE_ID"] = machineID
		}
	}

	// Apply user-defined labels first so that the system labels always take precedence.
	labels := spec.Container.Labels
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[api.LabelServiceID] = req.ServiceId
	labels[api.LabelServiceName] = spec.Name
	labels[api.LabelServiceMode] = spec.Mode
	labels[api.LabelManaged] = ""

	config := &container.Config{
		Cmd:        spec.Container.Command,
		Entrypoint: spec.Container.Entrypoint,
		Hostname:   containerName,
		Image:      spec.Container.Image,
		Labels:     labels,
		User:       spec.Container.User,
		Tty:        spec.Container.Tty,
		OpenStdin:  spec.Container.OpenStdin,
	}
	if hc := spec.Container.Healthcheck; hc != nil {
		if hc.Disable {
			config.Healthcheck = &container.HealthConfig{
				Test: []string{"NONE"},
			}
		} else {
			config.Healthcheck = &container.HealthConfig{
				Test:          hc.Test,
				Interval:      hc.Interval,
				Timeout:       hc.Timeout,
				StartPeriod:   hc.StartPeriod,
				StartInterval: hc.StartInterval,
				Retries:       int(hc.Retries),
			}
		}
	}

	// TODO: do not set the ports as container labels once migrated to retrieve them from the spec in DB.
	if len(spec.Ports) > 0 {
		encodedPorts := make([]string, len(spec.Ports))
		for i, p := range spec.Ports {
			encodedPorts[i], err = p.String()
			if err != nil {
				return nil, fmt.Errorf("encode service port spec: %w", err)
			}
		}

		config.Labels[api.LabelServicePorts] = strings.Join(encodedPorts, ",")
	}

	mounts, err := ToDockerMounts(spec.Volumes, spec.Container.VolumeMounts)
	if err != nil {
		return nil, err
	}
	if err = s.verifyDockerVolumesExist(ctx, mounts); err != nil {
		return nil, err
	}

	portBindings, err := hostPortBindings(spec.Ports)
	if err != nil {
		return nil, err
	}

	hostConfig := &container.HostConfig{
		CapAdd:       spec.Container.CapAdd,
		CapDrop:      spec.Container.CapDrop,
		Binds:        spec.Container.Volumes,
		Init:         spec.Container.Init,
		Mounts:       mounts,
		PidMode:      container.PidMode(spec.Container.PidMode),
		PortBindings: portBindings,
		Privileged:   spec.Container.Privileged,
		Resources: container.Resources{
			NanoCPUs:          spec.Container.Resources.CPU,
			Memory:            spec.Container.Resources.Memory,
			MemoryReservation: spec.Container.Resources.MemoryReservation,
			Devices:           toDockerDevices(spec.Container.Resources.Devices),
			DeviceRequests:    spec.Container.Resources.DeviceReservations,
			Ulimits:           toDockerUlimits(spec.Container.Resources.Ulimits),
		},
		// Restart service containers if they exit or a machine restarts unless they are explicitly stopped.
		// For one-off containers and batch jobs we plan to use a different service type/mode.
		RestartPolicy: container.RestartPolicy{
			Name: container.RestartPolicyUnlessStopped,
		},
		Runtime: spec.Container.Runtime,
		ShmSize: spec.Container.Resources.SharedMemory,
		Sysctls: spec.Container.Sysctls,
	}

	// Configure the container to use the internal DNS server if it's available.
	dnsIP := s.internalDNSIP()
	if dnsIP.IsValid() {
		hostConfig.DNS = []string{dnsIP.String()}
		// Optimize DNS resolution for service discovery by appending the search domain to names without a dot.
		// For example, the first attempt for "my-service" will be "my-service.internal".
		hostConfig.DNSOptions = []string{"ndots:1"}
		hostConfig.DNSSearch = []string{dns.InternalDomain}
	}

	if spec.Container.LogDriver != nil {
		hostConfig.LogConfig = container.LogConfig{
			Type:   spec.Container.LogDriver.Name,
			Config: spec.Container.LogDriver.Options,
		}
	}

	// Strip the container configuration that doesn't make sense for the pre-deploy hook and apply its overrides.
	if spec.PreDeploy != nil && req.ContainerType == pb.CreateServiceContainerRequest_PRE_DEPLOY {
		// Keep the user-defined labels but replace the service mode and ports labels with the hook label.
		delete(config.Labels, api.LabelServiceMode)
		delete(config.Labels, api.LabelServicePorts)
		config.Labels[api.LabelHook] = api.LabelHookPreDeploy
		config.Healthcheck = &container.HealthConfig{
			Test: []string{"NONE"},
		}
		hostConfig.PortBindings = nil
		hostConfig.RestartPolicy = container.RestartPolicy{
			Name: container.RestartPolicyDisabled,
		}

		// Apply the pre-deploy hook overrides.
		config.Cmd = spec.PreDeploy.Command

		maps.Copy(envVars, spec.PreDeploy.Env)
		envVars["UNCLOUD_HOOK_PRE_DEPLOY"] = "true"

		if spec.PreDeploy.Privileged != nil {
			hostConfig.Privileged = *spec.PreDeploy.Privileged
		}
		if spec.PreDeploy.User != "" {
			config.User = spec.PreDeploy.User
		}
	}

	config.Env = envVars.ToSlice()
	networkConfig := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			NetworkName: {},
		},
	}

	resp, err := s.client.ContainerCreate(ctx, config, hostConfig, networkConfig, nil, containerName)
	if err != nil {
		return nil, dockerStatus(err)
	}

	// Inject configs into the created container
	if err = s.injectConfigs(ctx, resp.ID, spec); err != nil {
		// Remove the container if config injection fails
		_ = s.client.ContainerRemove(ctx, resp.ID, container.RemoveOptions{RemoveVolumes: true})
		return nil, status.Errorf(codes.Internal, "inject configs: %v", err)
	}

	respBytes, err := json.Marshal(resp)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal response: %v", err)
	}

	if err := s.service.saveSpec(resp.ID, desiredSpec); err != nil {
		_ = s.client.ContainerRemove(ctx, resp.ID, container.RemoveOptions{RemoveVolumes: true})
		return nil, status.Errorf(codes.Internal, "store service spec: %v", err)
	}
	// Docker emits create before we save the spec. Signal the observer only
	// after the write. A subsequent start or full scan also discovers the ID.
	select {
	case s.service.created <- resp.ID:
	default:
	}

	return &pb.CreateContainerResponse{Response: respBytes}, nil
}

func ToDockerMounts(volumes []api.VolumeSpec, mounts []api.VolumeMount) ([]mount.Mount, error) {
	dockerMounts := make([]mount.Mount, 0, len(mounts))
	for _, m := range mounts {
		idx := slices.IndexFunc(volumes, func(v api.VolumeSpec) bool {
			return v.Name == m.VolumeName
		})
		if idx == -1 {
			return nil, fmt.Errorf("volume mount references a volume that doesn't exist in the volumes spec: '%s'",
				m.VolumeName)
		}

		vol := volumes[idx].SetDefaults()
		if err := vol.Validate(); err != nil {
			return nil, fmt.Errorf("invalid volume: %w", err)
		}

		dm := mount.Mount{
			Type:     mount.Type(vol.Type),
			Target:   m.ContainerPath,
			ReadOnly: m.ReadOnly,
		}

		switch vol.Type {
		case api.VolumeTypeBind:
			dm.Source = vol.BindOptions.HostPath
			dm.BindOptions = toDockerBindOptions(vol.BindOptions)
		case api.VolumeTypeVolume:
			dm.Source = vol.DockerVolumeName()
			dm.VolumeOptions = &mount.VolumeOptions{
				NoCopy:       vol.VolumeOptions.NoCopy,
				Labels:       vol.VolumeOptions.Labels,
				Subpath:      vol.VolumeOptions.SubPath,
				DriverConfig: vol.VolumeOptions.Driver,
			}
		case api.VolumeTypeTmpfs:
			dm.TmpfsOptions = vol.TmpfsOptions
		default:
			return nil, fmt.Errorf("unsupported volume type: '%s'", vol.Type)
		}

		dockerMounts = append(dockerMounts, dm)
	}

	return dockerMounts, nil
}

// ServiceSpec.Validate already checked every config reference before container creation.
func (s *Server) injectConfigs(ctx context.Context, containerID string, spec api.ServiceSpec) error {
	content := make(map[string][]byte, len(spec.Configs))
	for _, config := range spec.Configs {
		content[config.Name] = config.Content
	}
	for _, m := range spec.Container.ConfigMounts {
		if m.ContainerPath == "" {
			m.ContainerPath = filepath.Join("/", m.ConfigName)
		}
		if err := s.copyConfig(ctx, containerID, m, content[m.ConfigName]); err != nil {
			return fmt.Errorf("copy config file '%s' to container: %w", m.ConfigName, err)
		}
		slog.Debug("Injected config into container",
			"config", m.ConfigName, "container", containerID[:12], "target", m.ContainerPath)
	}
	return nil
}

func (s *Server) copyConfig(ctx context.Context, containerID string, m api.ConfigMount, content []byte) error {
	uid, err := m.GetNumericUid()
	if err != nil {
		return err
	}
	gid, err := m.GetNumericGid()
	if err != nil {
		return err
	}
	header := &tar.Header{
		Name:    strings.TrimPrefix(m.ContainerPath, "/"),
		Size:    int64(len(content)),
		Mode:    0o444,
		ModTime: time.Now(),
	}
	if m.Mode != nil {
		header.Mode = int64(*m.Mode)
	}
	if uid != nil {
		header.Uid = int(*uid)
	}
	if gid != nil {
		header.Gid = int(*gid)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("write tar header: %w", err)
	}
	if _, err := tw.Write(content); err != nil {
		return fmt.Errorf("write content to tar: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar writer: %w", err)
	}

	// Extract at the root so Docker creates missing parent directories.
	return s.client.CopyToContainer(ctx, containerID, "/", &buf, container.CopyToContainerOptions{CopyUIDGID: true})
}

func toDockerBindOptions(opts *api.BindOptions) *mount.BindOptions {
	if opts == nil {
		return nil
	}

	dockerOpts := &mount.BindOptions{
		Propagation:      opts.Propagation,
		CreateMountpoint: opts.CreateHostPath,
	}

	switch opts.Recursive {
	case "disabled":
		dockerOpts.NonRecursive = true
	case "writable":
		dockerOpts.ReadOnlyNonRecursive = true
	case "readonly":
		dockerOpts.ReadOnlyForceRecursive = true
	}

	return dockerOpts
}

func toDockerUlimits(ulimits map[string]api.Ulimit) []*units.Ulimit {
	if len(ulimits) == 0 {
		return nil
	}

	dockerUlimits := make([]*units.Ulimit, 0, len(ulimits))
	for name, u := range ulimits {
		dockerUlimits = append(dockerUlimits, &units.Ulimit{
			Name: name,
			Soft: u.Soft,
			Hard: u.Hard,
		})
	}

	return dockerUlimits
}

// hostPortBindings converts the host mode ports to Docker port bindings. Several ports can publish the same
// container port, for example on an IPv4 and an IPv6 address. Their bindings are all kept for that container port.
func hostPortBindings(ports []api.PortSpec) (nat.PortMap, error) {
	portBindings := make(nat.PortMap)
	for _, p := range ports {
		if p.Mode != api.PortModeHost {
			continue
		}
		hostPort := strconv.Itoa(int(p.PublishedPort))

		hostIPs := []string{""}
		if p.HostIP.IsValid() {
			hostIPs = []string{p.HostIP.String()}
		} else if p.HostPrefix.IsValid() {
			addrs, err := addrOfPrefix(p.HostPrefix)
			if err != nil {
				return nil, err
			}
			hostIPs = addrs
		}

		port := nat.Port(fmt.Sprintf("%d/%s", p.ContainerPort, p.Protocol))
		for _, ip := range hostIPs {
			portBindings[port] = append(portBindings[port], nat.PortBinding{
				HostIP:   ip,
				HostPort: hostPort,
			})
		}
	}

	return portBindings, nil
}

func toDockerDevices(devices []api.DeviceMapping) []container.DeviceMapping {
	if len(devices) == 0 {
		return nil
	}

	dockerDevices := make([]container.DeviceMapping, 0, len(devices))
	for _, d := range devices {
		dockerDevices = append(dockerDevices, container.DeviceMapping{
			PathOnHost:        d.HostPath,
			PathInContainer:   d.ContainerPath,
			CgroupPermissions: d.CgroupPermissions,
		})
	}

	return dockerDevices
}

// verifyDockerVolumesExist checks if the Docker named volumes referenced in the mounts exist on the machine.
func (s *Server) verifyDockerVolumesExist(ctx context.Context, mounts []mount.Mount) error {
	for _, m := range mounts {
		if m.Type != mount.TypeVolume {
			continue
		}

		// TODO: non-local volume drivers should likely be handled differently (needs proper investigation).
		if _, err := s.client.VolumeInspect(ctx, m.Source); err != nil {
			if errdefs.IsNotFound(err) {
				return status.Errorf(codes.NotFound, "volume '%s' not found", m.Source)
			}
			return status.Errorf(codes.Internal, "inspect volume '%s': %v", m.Source, err.Error())
		}
		// TODO: check if the volume driver and options are the same as in the mount and fail if not.
		//  Should we even ignore driver-specific options in the volume spec for externally managed volumes?
		//  Instead, just inspect the existing volume and construct the mount from it.
	}

	return nil
}

func (s *Server) InspectServiceContainer(ctx context.Context, req *pb.InspectContainerRequest) (*wrapperspb.BytesValue, error) {
	ctr, err := s.service.InspectServiceContainer(ctx, req.Id)
	if err != nil {
		return nil, dockerStatus(err)
	}
	return inspection(ctr)
}

func (s *Server) ListServiceContainers(
	ctx context.Context, req *pb.ListServiceContainersRequest,
) (*wrapperspb.BytesValue, error) {
	containers, err := s.service.ListServiceContainers(ctx, req.ServiceNames...)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return inspection(containers)
}

func inspection(value any) (*wrapperspb.BytesValue, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode owner inspection: %v", err)
	}
	return wrapperspb.Bytes(data), nil
}

// RemoveServiceContainer removes the container before discarding its spec.
func (s *Server) RemoveServiceContainer(ctx context.Context, req *pb.RemoveContainerRequest) (*emptypb.Empty, error) {
	ctrID := req.Id
	// If the ID is not a full Docker ID, inspect the container to get its full ID.
	if !fullDockerIDRegex.MatchString(req.Id) {
		ctr, err := s.client.ContainerInspect(ctx, req.Id)
		if err != nil {
			return nil, dockerStatus(err)
		}
		ctrID = ctr.ID
	}

	var opts container.RemoveOptions
	if err := decodeOptions(req.Options, &opts); err != nil {
		return nil, err
	}
	if err := s.client.ContainerRemove(ctx, ctrID, opts); err != nil {
		return nil, dockerStatus(err)
	}

	s.service.specMu.Lock()
	defer s.service.specMu.Unlock()
	if err := os.Remove(s.service.specPath(ctrID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("Failed to remove service spec.", "err", err, "id", ctrID)
	}

	return &emptypb.Empty{}, nil
}

// UpdateServiceContainer updates the requested properties of a service container in place without recreating it.
func (s *Server) UpdateServiceContainer(
	ctx context.Context, req *pb.UpdateServiceContainerRequest,
) (*emptypb.Empty, error) {
	opts := api.UpdateContainerOptions{
		CPU:               req.Cpu,
		Memory:            req.Memory,
		MemoryReservation: req.MemoryReservation,
	}
	if req.ServiceLabels != nil {
		labels := req.ServiceLabels.Labels
		opts.ServiceLabels = &labels
	}

	if err := s.service.UpdateServiceContainer(ctx, req.Id, opts); err != nil {
		switch {
		case errdefs.IsNotFound(err):
			return nil, status.Error(codes.NotFound, err.Error())
		case errdefs.IsInvalidArgument(err):
			return nil, status.Error(codes.InvalidArgument, err.Error())
		case errdefs.IsFailedPrecondition(err):
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		default:
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	return &emptypb.Empty{}, nil
}

const logsHeartbeatInterval = 200 * time.Millisecond

func (s *Server) ContainerLogs(req *pb.LogsRequest, stream grpc.ServerStreamingServer[pb.LogEntry]) error {
	ctx := stream.Context()
	ctr, err := s.client.ContainerInspect(ctx, req.Id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return status.Errorf(codes.NotFound, "inspect container '%s': %v", req.Id, err)
		}
		return status.Errorf(codes.Internal, "get container logs: inspect container '%s': %v", req.Id, err)
	}
	reader, err := s.client.ContainerLogs(ctx, req.Id, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     req.Follow,
		Tail:       strconv.Itoa(int(req.Tail)),
		Since:      req.Since,
		Until:      req.Until,
		Timestamps: true,
	})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return status.Error(codes.NotFound, err.Error())
		}
		return status.Errorf(codes.Internal, "get container logs: %v", err)
	}
	stop := context.AfterFunc(ctx, func() { reader.Close() })
	defer func() {
		if stop() {
			reader.Close()
		}
	}()

	send := func(entry *pb.LogEntry) error {
		if err := stream.Send(entry); err != nil {
			if entry.Stream == pb.LogEntry_HEARTBEAT {
				return status.Errorf(codes.Internal, "send log stream heartbeat: %v", err)
			}
			return status.Errorf(codes.Internal, "send log entry: %v", err)
		}
		return nil
	}
	tty := ctr.Config != nil && ctr.Config.Tty
	if req.Follow {
		err = followContainerLogs(ctx, reader, tty, send)
	} else {
		err = copyContainerLogs(reader, tty, send)
	}
	if status.Code(err) == codes.Internal {
		return err
	}
	if ctx.Err() != nil {
		return status.Error(codes.Canceled, ctx.Err().Error())
	}
	if err != nil {
		return status.Errorf(codes.Internal, "copy container logs: %v", err)
	}
	return nil
}

// Docker can block on an idle container. Keep a single gRPC sender free to advance the merger's watermark.
func followContainerLogs(ctx context.Context, reader io.Reader, tty bool, send func(*pb.LogEntry) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	entries := make(chan *pb.LogEntry)
	done := make(chan error, 1)
	go func() {
		done <- copyContainerLogs(reader, tty, func(entry *pb.LogEntry) error {
			select {
			case entries <- entry:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	lastSent := time.Now()
	ticker := time.NewTicker(logsHeartbeatInterval)
	defer ticker.Stop()
	for {
		var entry *pb.LogEntry
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case entry = <-entries:
		case now := <-ticker.C:
			if now.Sub(lastSent) < logsHeartbeatInterval {
				continue
			}
			// Leave room for an earlier Docker frame still being decoded.
			entry = &pb.LogEntry{
				Stream:    pb.LogEntry_HEARTBEAT,
				Timestamp: timestamppb.New(now.Add(-logsHeartbeatInterval)),
			}
		}
		if err := send(entry); err != nil {
			return err
		}
		lastSent = entry.Timestamp.AsTime()
	}
}

func copyContainerLogs(src io.Reader, tty bool, send func(*pb.LogEntry) error) error {
	stdout := logWriter{pb.LogEntry_STDOUT, send}
	if !tty {
		_, err := stdcopy.StdCopy(stdout, logWriter{pb.LogEntry_STDERR, send}, src)
		return err
	}

	// TTY logs have no Docker frame headers. Keep the newline and any partial final line.
	reader := bufio.NewReader(src)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if _, writeErr := stdout.Write(line); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type logWriter struct {
	stream pb.LogEntry_StreamType
	send   func(*pb.LogEntry) error
}

func (w logWriter) Write(data []byte) (int, error) {
	var timestamp time.Time
	message := data
	if len(data) > 30 && data[4] == '-' && data[7] == '-' && data[10] == 'T' {
		if prefix, rest, ok := bytes.Cut(data, []byte(" ")); ok {
			timestamp, _ = time.Parse(time.RFC3339Nano, string(prefix))
			message = rest
		}
	}
	err := w.send(&pb.LogEntry{
		Stream:    w.stream,
		Timestamp: timestamppb.New(timestamp),
		Message:   bytes.Clone(message), // StdCopy reuses its buffer after Write returns.
	})
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

// receiveExecConfig receives and validates the initial exec configuration from the stream.
func (s *Server) receiveExecConfig(stream pb.Docker_ExecContainerServer) (*pb.ExecConfig, api.ExecOptions, error) {
	req, err := stream.Recv()
	if err != nil {
		return nil, api.ExecOptions{}, status.Errorf(codes.InvalidArgument, "receive config: %v", err)
	}

	execConfig := req.GetConfig()
	if execConfig == nil {
		return nil, api.ExecOptions{}, status.Error(codes.InvalidArgument, "first message must contain exec config")
	}

	// Unmarshal the Uncloud's execOpts
	var execOpts api.ExecOptions
	if err := json.Unmarshal(execConfig.Options, &execOpts); err != nil {
		return nil, api.ExecOptions{}, status.Errorf(codes.InvalidArgument, "unmarshal exec config: %v", err)
	}

	return execConfig, execOpts, nil
}

// handleServerExecInput reads from the gRPC stream and writes to Docker stdin, handling resize requests.
func (s *Server) handleServerExecInput(
	ctx context.Context,
	stream pb.Docker_ExecContainerServer,
	attachConn types.HijackedResponse,
	execID string,
	tty bool,
) error {
	slog.Debug("Input goroutine started", "exec_id", execID, "tty", tty)
	defer slog.Debug("Input goroutine exited", "exec_id", execID)

	defer attachConn.CloseWrite()
	for {
		select {
		case <-ctx.Done():
			slog.Debug("Input goroutine context canceled via context", "exec_id", execID)
			return nil
		default:
		}

		req, err := stream.Recv()
		switch {
		case errors.Is(err, io.EOF):
			slog.Debug("Input goroutine received EOF", "exec_id", execID)
			return nil
		case status.Code(err) == codes.Canceled:
			// Can be the case when the output goroutine ends and the stream context is canceled.
			slog.Debug("Input goroutine context canceled", "exec_id", execID)
			return nil
		case err == nil:
			// continue processing
		default:
			return fmt.Errorf("receive from stream: %w", err)
		}

		switch payload := req.Payload.(type) {
		case *pb.ExecContainerRequest_Stdin:
			if _, err := attachConn.Conn.Write(payload.Stdin); err != nil {
				return fmt.Errorf("write to stdin: %w", err)
			}
		case *pb.ExecContainerRequest_Resize:
			if tty {
				resizeOpts := container.ResizeOptions{
					Height: uint(payload.Resize.Height),
					Width:  uint(payload.Resize.Width),
				}
				if err := s.client.ContainerExecResize(ctx, execID, resizeOpts); err != nil {
					slog.Warn("Failed to resize TTY", "err", err, "exec_id", execID)
				}
			}
		}
	}
}

// grpcStreamWriter is a writer that sends data to a gRPC stream as stdout or stderr.
type grpcStreamWriter struct {
	stream   pb.Docker_ExecContainerServer
	isStderr bool
}

func (w *grpcStreamWriter) Write(p []byte) (n int, err error) {
	data := bytes.Clone(p)
	resp := &pb.ExecContainerResponse{}
	if w.isStderr {
		resp.Payload = &pb.ExecContainerResponse_Stderr{Stderr: data}
	} else {
		resp.Payload = &pb.ExecContainerResponse_Stdout{Stdout: data}
	}

	if err := w.stream.Send(resp); err != nil {
		return 0, err
	}
	return len(p), nil
}

// ExecContainer executes a command in a running container with bidirectional streaming for stdin/stdout/stderr.
func (s *Server) ExecContainer(stream pb.Docker_ExecContainerServer) error {
	slog.Debug("ExecContainer server-side called")
	defer slog.Debug("ExecContainer server-side ended")

	ctx := stream.Context()

	// Receive and validate configuration
	execConfig, execOpts, err := s.receiveExecConfig(stream)
	if err != nil {
		return err
	}

	// Convert to Docker's ExecOptions
	dockerExecOpts := container.ExecOptions{
		Cmd:          execOpts.Command,
		AttachStdin:  execOpts.AttachStdin,
		AttachStdout: execOpts.AttachStdout,
		AttachStderr: execOpts.AttachStderr,
		Tty:          execOpts.Tty,
		User:         execOpts.User,
		Privileged:   execOpts.Privileged,
		WorkingDir:   execOpts.WorkingDir,
		Env:          execOpts.Env,
	}

	// Create the exec instance
	execResp, err := s.client.ContainerExecCreate(ctx, execConfig.ContainerId, dockerExecOpts)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return status.Error(codes.NotFound, err.Error())
		}
		return status.Errorf(codes.Internal, "create exec: %v", err)
	}

	// Send the exec ID back to the client
	if err := stream.Send(&pb.ExecContainerResponse{
		Payload: &pb.ExecContainerResponse_ExecId{ExecId: execResp.ID},
	}); err != nil {
		return status.Errorf(codes.Internal, "send exec ID: %v", err)
	}
	slog.Debug("Sent exec ID to the client", "exec_id", execResp.ID)

	// For detached mode, start without attaching
	if execOpts.Detach {
		dockerStartOpts := container.ExecStartOptions{
			Tty:    dockerExecOpts.Tty,
			Detach: true,
		}
		if err := s.client.ContainerExecStart(ctx, execResp.ID, dockerStartOpts); err != nil {
			return status.Errorf(codes.Internal, "start exec: %v", err)
		}
		return nil
	}

	// For attached mode, attach to the exec instance
	attachOpts := container.ExecAttachOptions{
		Tty: dockerExecOpts.Tty,
	}
	attachConn, err := s.client.ContainerExecAttach(ctx, execResp.ID, attachOpts)
	if err != nil {
		return status.Errorf(codes.Internal, "attach to exec: %v", err)
	}
	defer attachConn.Close()
	// The Docker client doesn't close the attached connection when ctx is done. Close it to stop waiting for output
	// from an idle process when the client disconnects or the machine shuts down.
	defer context.AfterFunc(ctx, attachConn.Close)()

	// Create a cancelable context for the input handler
	handlerCtx, cancelInput := context.WithCancel(ctx)

	if dockerExecOpts.AttachStdin {
		go func() {
			err := s.handleServerExecInput(handlerCtx, stream, attachConn, execResp.ID, dockerExecOpts.Tty)
			if err != nil {
				slog.Warn("Error in exec input handler", "err", err, "exec_id", execResp.ID)
			}
		}()
	} else {
		// If not attaching stdin, close the write side immediately
		attachConn.CloseWrite()
	}

	// Docker multiplexes stdout and stderr only for non-TTY sessions.
	stdout := &grpcStreamWriter{stream: stream}
	if dockerExecOpts.Tty {
		_, err = io.Copy(stdout, attachConn.Reader)
	} else {
		stderr := &grpcStreamWriter{stream: stream, isStderr: true}
		_, err = stdcopy.StdCopy(stdout, stderr, attachConn.Reader)
	}
	cancelInput()
	if ctx.Err() != nil {
		// The attached connection may have been closed before the process exited, so don't report an exit code.
		return status.FromContextError(ctx.Err()).Err()
	}
	if err != nil && err != io.EOF {
		slog.Warn("Error in exec output handler", "err", err, "exec_id", execResp.ID)
	}

	inspectResp, err := s.client.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		slog.Error("Failed to inspect exec after completion", "err", err, "exec_id", execResp.ID)
		return status.Errorf(codes.Internal, "inspect exec: %v", err)
	}

	// Send the exit code
	slog.Debug("Sending exec exit code", "exec_id", execResp.ID, "exit_code", inspectResp.ExitCode)
	if err := stream.Send(&pb.ExecContainerResponse{
		Payload: &pb.ExecContainerResponse_ExitCode{ExitCode: int32(inspectResp.ExitCode)},
	}); err != nil {
		slog.Error("Failed to send exec exit code", "err", err, "exec_id", execResp.ID)
		return status.Errorf(codes.Internal, "send exit code: %v", err)
	}

	return nil
}

// PresentImageBlobs is a hint. If the store is unavailable Docker can still load a full archive.
func (s *Server) PresentImageBlobs(ctx context.Context, req *pb.ImageBlobs) (*pb.ImageBlobs, error) {
	var present pb.ImageBlobs
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := s.client.Info(ctx)
	if err != nil || !usesContainerd(info) || info.Containerd == nil {
		return &present, nil
	}
	store := info.Containerd
	if !filepath.IsAbs(store.Address) || store.Namespaces.Containers == "" {
		return &present, nil
	}
	conn, err := grpc.NewClient("unix://"+store.Address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return &present, nil
	}
	defer conn.Close()
	blobs := content.NewContentClient(conn)
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("containerd-namespace", store.Namespaces.Containers))
	for _, d := range req.Digests {
		if err := digest.Digest(d).Validate(); err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid image blob digest")
		}
		_, err := blobs.Info(ctx, &content.InfoRequest{Digest: d})
		switch status.Code(err) {
		case codes.OK:
			present.Digests = append(present.Digests, d)
		case codes.NotFound:
		default:
			return &present, nil
		}
	}
	return &present, nil
}

type imageReader struct {
	pb.Docker_LoadImageServer
	pending []byte
}

func (r *imageReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		chunk, err := r.Recv()
		if err != nil {
			return 0, err
		}
		r.pending = chunk.Data
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (s *Server) LoadImage(stream pb.Docker_LoadImageServer) error {
	resp, err := s.client.ImageLoad(stream.Context(), &imageReader{Docker_LoadImageServer: stream}, client.ImageLoadWithQuiet(true))
	if err != nil {
		return status.Errorf(codes.Internal, "load image: %v", err)
	}
	defer resp.Body.Close()
	if err := checkLoad(resp.Body); err != nil {
		return err
	}
	return stream.SendAndClose(&emptypb.Empty{})
}

// Docker may report an unpack failure as plain progress after "Loaded image".
func checkLoad(body io.Reader) error {
	decoder := json.NewDecoder(body)
	for {
		var msg jsonmessage.JSONMessage
		err := decoder.Decode(&msg)
		if err == io.EOF && decoder.InputOffset() > 0 {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Internal, "decode Docker load response: %v", err)
		}
		if msg.Error != nil {
			return status.Error(codes.Internal, msg.Error.Message)
		}
		if msg.ErrorMessage != "" {
			return status.Error(codes.Internal, msg.ErrorMessage)
		}
		if strings.HasPrefix(strings.TrimSpace(msg.Stream), "Error unpacking image") {
			return status.Error(codes.Internal, strings.TrimSpace(msg.Stream))
		}
	}
}
