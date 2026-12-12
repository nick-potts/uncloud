package api

import (
	"context"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/api/pb"
)

type Client interface {
	ContainerClient
	DNSClient
	ImageClient
	LogsClient
	MachineClient
	ServiceClient
	VolumeClient
}

type ContainerClient interface {
	// OnMachine binds operations on full container IDs to their known owner.
	OnMachine(machineID, machineName, serviceName string) ContainerOperations
	ExecContainer(ctx context.Context, serviceNameOrID, containerNameOrID string, config ExecOptions) (int, error)
}

// ContainerOperations addresses a single owner. Use the full Docker ID from
// the plan or the preceding create, even when the entry has disappeared.
type ContainerOperations interface {
	CreateContainer(ctx context.Context, serviceID string, spec ServiceSpec) (CreateContainerResponse, error)
	CreatePreDeployHookContainer(ctx context.Context, serviceID string, spec ServiceSpec) (CreateContainerResponse, error)
	InspectContainer(ctx context.Context, id string) (MachineServiceContainer, error)
	StartContainer(ctx context.Context, id string) error
	WaitContainerHealthy(ctx context.Context, id string, opts WaitContainerHealthyOptions) error
	WaitForExit(ctx context.Context, id string) (int64, error)
	StopContainer(ctx context.Context, id string, opts container.StopOptions) error
	RemoveContainer(ctx context.Context, id string, opts container.RemoveOptions) error
	UpdateContainer(ctx context.Context, id string, opts UpdateContainerOptions) error
}

type DNSClient interface {
	GetDomain(ctx context.Context) (ClusterDomain, error)
}

type ImageClient interface {
	ListImages(ctx context.Context, filter ImageFilter) ([]MachineImages, error)
	RemoveImage(ctx context.Context, image string, opts RemoveImageOptions) ([]MachineImageRemoval, error)
}

type LogsClient interface {
	ServiceLogs(
		ctx context.Context, serviceNameOrID string, opts ServiceLogsOptions,
	) (Service, <-chan ServiceLogEntry, error)
	MachineLogs(ctx context.Context, unit string, opts ServiceLogsOptions) (<-chan ServiceLogEntry, error)
}

type MachineClient interface {
	InspectMachine(ctx context.Context, id string) (*pb.MachineMember, error)
	ListMachines(ctx context.Context, namesOrIDs []string) (MachineMembersList, error)
	UpdateMachine(ctx context.Context, nameOrID string, req *pb.UpdateMachineRequest) (*pb.MachineInfo, error)
	RenameMachine(ctx context.Context, nameOrID, newName string) (*pb.MachineInfo, error)
}

type ServiceClient interface {
	RunService(ctx context.Context, spec ServiceSpec) (RunServiceResponse, error)
	InspectService(ctx context.Context, id string) (Service, error)
	RemoveService(ctx context.Context, id string) error
	StopService(ctx context.Context, id string, opts container.StopOptions) error
	StartService(ctx context.Context, id string) error
}

type VolumeClient interface {
	CreateVolume(ctx context.Context, machineNameOrID string, opts volume.CreateOptions) (MachineVolume, error)
	ListVolumes(ctx context.Context, filter *VolumeFilter) ([]MachineVolume, error)
	RemoveVolume(ctx context.Context, machineNameOrID, volumeName string, force bool) error
}

// Result is one machine's answer to an operation issued to multiple machines.
// Machine identifies the destination even when the call failed.
type Result[T any] struct {
	Machine *pb.MachineInfo
	Value   T
	Err     error
}
