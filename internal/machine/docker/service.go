package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	"github.com/moby/sys/atomicwriter"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Service combines Docker's live state with the desired spec for each container.
type Service struct {
	Client            client.APIClient
	dataDir           string
	specMu            sync.Mutex
	containersChanged chan struct{}
}

func NewService(client client.APIClient, dataDir string) *Service {
	return &Service{
		Client:            client,
		dataDir:           dataDir,
		containersChanged: make(chan struct{}, 1),
	}
}

// Use the full ID returned by Docker, never a caller-supplied name or prefix.
func (s *Service) specPath(id string) string {
	return filepath.Join(s.dataDir, "containers", id+".json")
}

func (s *Service) saveSpec(id string, spec api.ServiceSpec) error {
	data, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("marshal service spec: %w", err)
	}
	path := s.specPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicwriter.WriteFile(path, data, 0o600)
}

// NotifyContainersChanged wakes the controller when a spec changes without a Docker event.
func (s *Service) NotifyContainersChanged() {
	select {
	case s.containersChanged <- struct{}{}:
	default:
	}
}

func (s *Service) ContainersChanged() <-chan struct{} {
	return s.containersChanged
}

func (s *Service) InspectServiceContainer(ctx context.Context, nameOrID string) (api.ServiceContainer, error) {
	var serviceCtr api.ServiceContainer

	ctr, err := s.Client.ContainerInspect(ctx, nameOrID)
	if err != nil {
		return serviceCtr, err
	}
	if _, ok := ctr.Config.Labels[api.LabelManaged]; !ok {
		return serviceCtr, fmt.Errorf("container '%s' is not managed by Uncloud", nameOrID)
	}

	ctr.Name = strings.TrimPrefix(ctr.Name, "/")
	serviceCtr.Container = api.Container{InspectResponse: ctr}

	specBytes, err := os.ReadFile(s.specPath(ctr.ID))
	if errors.Is(err, os.ErrNotExist) {
		return serviceCtr, fmt.Errorf("service spec not found for container '%s'", ctr.ID)
	}
	if err != nil {
		return serviceCtr, fmt.Errorf("read service spec: %w", err)
	}

	if err = json.Unmarshal(specBytes, &serviceCtr.ServiceSpec); err != nil {
		return serviceCtr, fmt.Errorf("unmarshal service spec for container '%s': %w", ctr.ID, err)
	}

	return serviceCtr, nil
}

// UpdateServiceContainer updates the requested properties of a service container in place without recreating it.
// It applies the CPU and memory limits to the container and updates the service spec stored for the container.
func (s *Service) UpdateServiceContainer(ctx context.Context, id string, opts api.UpdateContainerOptions) error {
	if opts.ServiceLabels != nil {
		if err := api.ValidateLabelKeys(*opts.ServiceLabels); err != nil {
			return errdefs.ErrInvalidArgument.WithMessage(fmt.Sprintf("invalid service labels: %v", err))
		}
	}

	ctr, err := s.InspectServiceContainer(ctx, id)
	if err != nil {
		return err
	}
	spec := ctr.ServiceSpec

	resources := spec.Container.Resources
	if opts.CPU != nil {
		resources.CPU = *opts.CPU
	}
	if opts.Memory != nil {
		resources.Memory = *opts.Memory
	}
	if opts.MemoryReservation != nil {
		resources.MemoryReservation = *opts.MemoryReservation
	}
	if resources.CPU < 0 || resources.Memory < 0 || resources.MemoryReservation < 0 {
		return errdefs.ErrInvalidArgument.WithMessage("CPU and memory limits must not be negative")
	}
	// Compare with the limits Docker applies to the container rather than the stored spec. They may differ if
	// a previous update applied the limits but failed to store the spec, or the container was updated outside
	// of Uncloud.
	applied := ctr.AppliedResources()
	if err = applied.ValidateUpdateInPlace(resources); err != nil {
		return errdefs.ErrFailedPrecondition.WithMessage(
			fmt.Sprintf("container '%s' can't be updated without recreating it: %v", ctr.ID, err))
	}

	// Only CPU and memory limits can differ after the in-place update check above.
	if !applied.Equals(resources) {
		updateResources := container.Resources{
			NanoCPUs:          resources.CPU,
			Memory:            resources.Memory,
			MemoryReservation: resources.MemoryReservation,
		}
		// Docker defaults the swap limit to twice the memory limit when creating a container and rejects raising
		// the memory limit above the current swap limit, so update both to keep the same semantics.
		if resources.Memory > 0 {
			updateResources.MemorySwap = 2 * resources.Memory
		}
		if _, err = s.Client.ContainerUpdate(ctx, ctr.ID, container.UpdateConfig{
			Resources: updateResources,
		}); err != nil {
			return fmt.Errorf("update container resources: %w", err)
		}
	}
	spec.Container.Resources = resources

	if opts.ServiceLabels != nil {
		spec.Labels = nil
		if len(*opts.ServiceLabels) > 0 {
			spec.Labels = *opts.ServiceLabels
		}
	}

	// A removal during ContainerUpdate must not let this write recreate the spec.
	s.specMu.Lock()
	defer s.specMu.Unlock()
	if _, err := os.Stat(s.specPath(ctr.ID)); errors.Is(err, os.ErrNotExist) {
		return errdefs.ErrNotFound.WithMessage(fmt.Sprintf("service spec not found for container '%s'", ctr.ID))
	} else if err != nil {
		return err
	}
	if err := s.saveSpec(ctr.ID, spec); err != nil {
		return fmt.Errorf("update service spec: %w", err)
	}
	s.NotifyContainersChanged()

	return nil
}

// ListServiceContainers includes stopped replicas and hooks. Filtering on the
// summary avoids inspecting unrelated services during deployment.
func (s *Service) ListServiceContainers(ctx context.Context, names ...string) ([]api.ServiceContainer, error) {
	containerSummaries, err := s.Client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", api.LabelServiceID), filters.Arg("label", api.LabelManaged)),
	})
	if err != nil {
		return nil, err
	}

	result := []api.ServiceContainer{}
	selected := make(map[string]bool, len(names))
	for _, name := range names {
		selected[name] = true
	}
	for _, cs := range containerSummaries {
		if len(selected) != 0 && !selected[cs.Labels[api.LabelServiceID]] && !selected[cs.Labels[api.LabelServiceName]] {
			continue
		}

		ctr, err := s.InspectServiceContainer(ctx, cs.ID)
		if err != nil {
			return nil, fmt.Errorf("inspect service container %s: %w", cs.ID, err)
		}

		result = append(result, ctr)
	}

	return result, nil
}

// IsContainerdImageStoreEnabled checks if Docker is configured to use the containerd image store:
// https://docs.docker.com/engine/storage/containerd/
func (s *Service) IsContainerdImageStoreEnabled(ctx context.Context) (bool, error) {
	info, err := s.Client.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("get Docker info: %w", err)
	}

	return usesContainerd(info), nil
}

func usesContainerd(info system.Info) bool {
	return strings.Contains(fmt.Sprintf("%s", info.DriverStatus), "containerd.snapshotter")
}

// ListImages lists Docker images with the given options and indicates whether Docker is using the containerd
// image store. It always includes image manifests in the response if the store is containerd.
func (s *Service) ListImages(ctx context.Context, opts image.ListOptions) (api.Images, error) {
	var imagesResp api.Images

	// Always include the image manifests in the response.
	opts.Manifests = true
	images, err := s.Client.ImageList(ctx, opts)
	if err != nil {
		return imagesResp, status.Errorf(codes.Internal, "list images: %v", err)
	}

	isContainerdStore, err := s.IsContainerdImageStoreEnabled(ctx)
	if err != nil {
		return imagesResp, status.Errorf(codes.Internal, "check if Docker uses containerd image store: %v", err)
	}

	imagesResp = api.Images{
		Images:          images,
		ContainerdStore: isContainerdStore,
	}

	return imagesResp, nil
}
