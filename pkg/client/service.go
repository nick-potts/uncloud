package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (cli *Client) RunService(ctx context.Context, spec api.ServiceSpec) (api.RunServiceResponse, error) {
	var resp api.RunServiceResponse

	if err := spec.Validate(); err != nil {
		return resp, fmt.Errorf("invalid service spec: %w", err)
	}

	state, err := scheduler.InspectClusterState(ctx, cli, len(spec.MountedDockerVolumes()) > 0, spec.Name)
	if err != nil {
		return resp, fmt.Errorf("inspect cluster state: %w", err)
	}
	volumes, err := deploy.PlanVolumes(state, []api.ServiceSpec{spec})
	if err != nil {
		return resp, err
	}
	if _, exists := state.Services[spec.Name]; exists {
		return resp, fmt.Errorf("service with name '%s' already exists", spec.Name)
	}
	plan, err := deploy.PlanServiceWithState(ctx, cli, state, spec, deploy.Options{})
	if err != nil {
		return resp, err
	}
	for _, v := range volumes {
		if err := v.Execute(ctx, cli); err != nil {
			return resp, err
		}
	}
	if err := plan.Execute(ctx, cli); err != nil {
		return resp, err
	}
	return api.RunServiceResponse{ID: plan.ServiceID, Name: plan.ServiceName, Endpoints: plan.Spec.Endpoints()}, nil
}

// InspectServices reads the requested services by name for one deployment plan.
// Any missing owner could hold a replica, even if another owner answered.
func (cli *Client) InspectServices(ctx context.Context, names []string) (map[string]api.Service, error) {
	if len(names) == 0 {
		return nil, nil
	}
	services, err := cli.inspectServices(ctx, names, false)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]api.Service, len(services))
	for _, svc := range services {
		if _, ok := byName[svc.Name]; ok {
			return nil, fmt.Errorf("multiple services found with name %q, use the service ID instead", svc.Name)
		}
		byName[svc.Name] = svc
	}
	return byName, nil
}

// InspectService returns detailed information about a service and its containers.
// The nameOrID parameter can be either a service name or ID.
func (cli *Client) InspectService(ctx context.Context, nameOrID string) (api.Service, error) {
	var svc api.Service

	services, err := cli.inspectServices(ctx, []string{nameOrID}, true)
	if err != nil {
		return svc, err
	}
	if exact, ok := services[nameOrID]; ok {
		return exact, nil
	}
	switch len(services) {
	case 0:
		return svc, api.ErrNotFound
	case 1:
		for _, match := range services {
			return match, nil
		}
	}
	return svc, fmt.Errorf("multiple services found with name %q, use the service ID instead", nameOrID)
}

// A recovering entry can miss a live owner. Read Docker directly, including
// stopped containers and hooks. Planning requires every reply.
func (cli *Client) inspectServices(ctx context.Context, names []string, allowPartial bool) (serviceIndex, error) {
	machineContainers, err := cli.ServiceContainers(ctx, names...)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	services := make(serviceIndex)
	var failures []error
	for _, mc := range machineContainers {
		if err := mc.Err; err != nil {
			failure := fmt.Errorf("failed to list containers on machine %q: %w", mc.Machine.Name, err)
			failures = append(failures, failure)
			if allowPartial {
				tui.PrintWarning(failure.Error())
			}
			continue
		}
		services.add(mc.Machine.Id, mc.Machine.Name, mc.Value)
	}
	if len(failures) > 0 && (!allowPartial || len(services) == 0) {
		return nil, errors.Join(failures...)
	}
	return services, nil
}

func (cli *Client) RemoveService(ctx context.Context, id string) error {
	svc, err := cli.InspectService(ctx, id)
	if err != nil {
		return err
	}
	if svc.Name == CaddyServiceName {
		if err := cli.SetCaddyIngress(ctx, nil); err != nil {
			return err
		}
	}
	return cli.forEachContainer(ctx, svc, true, func(cli api.ContainerOperations, ctx context.Context, id string) error {
		if err := cli.StopContainer(ctx, id, container.StopOptions{}); err != nil && !errors.Is(err, api.ErrNotFound) {
			return fmt.Errorf("stop: %w", err)
		}
		err := cli.RemoveContainer(ctx, id, container.RemoveOptions{RemoveVolumes: true})
		if errors.Is(err, api.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("remove: %w", err)
		}
		return nil
	})
}

func (cli *Client) StopService(ctx context.Context, id string, opts container.StopOptions) error {
	svc, err := cli.InspectService(ctx, id)
	if err != nil {
		return err
	}
	return cli.forEachContainer(ctx, svc, true, func(cli api.ContainerOperations, ctx context.Context, id string) error {
		return cli.StopContainer(ctx, id, opts)
	})
}

func (cli *Client) StartService(ctx context.Context, id string) error {
	svc, err := cli.InspectService(ctx, id)
	if err != nil {
		return err
	}
	return cli.forEachContainer(ctx, svc, false, api.ContainerOperations.StartContainer)
}

func (cli *Client) forEachContainer(ctx context.Context, svc api.Service, includeHooks bool, run func(api.ContainerOperations, context.Context, string) error) error {
	containers := svc.Containers
	if includeHooks {
		containers = append(containers, svc.HookContainers...)
	}
	errs := make([]error, len(containers))
	var wg sync.WaitGroup
	for i, mc := range containers {
		wg.Go(func() {
			target := cli.OnMachine(mc.MachineID, mc.MachineName, svc.Name)
			if err := run(target, ctx, mc.Container.ID); err != nil {
				errs[i] = fmt.Errorf("container %s on %s: %w", mc.Container.ID, mc.MachineName, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// ListServices is a local, last-known view. Planning still inspects live Docker
// state because an observation cannot describe or replace a desired spec.
func (cli *Client) ListServices(ctx context.Context) ([]api.ServiceStatus, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := cli.ObservationsClient.ListReplicas(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	services := make(map[string]api.ServiceStatus)
	for {
		r, err := stream.Recv()
		if err == io.EOF {
			return slices.Collect(maps.Values(services)), nil
		}
		if err != nil {
			return nil, err
		}
		svc, ok := services[r.ServiceId]
		if !ok {
			svc = api.ServiceStatus{ID: r.ServiceId, Name: r.ServiceName, Mode: r.Mode}
		}
		if !r.Hook {
			svc.Containers = append(svc.Containers, r)
		}
		services[r.ServiceId] = svc
	}
}

type serviceIndex map[string]api.Service

func (services serviceIndex) add(owner, name string, records []api.ServiceContainer) {
	for _, ctr := range records {
		id := ctr.ServiceID()
		svc, ok := services[id]
		if !ok {
			svc = api.Service{ID: id, Name: ctr.ServiceName(), Mode: ctr.ServiceMode()}
		}
		mc := api.MachineServiceContainer{MachineID: owner, MachineName: name, Container: ctr}
		if ctr.IsHook() {
			svc.HookContainers = append(svc.HookContainers, mc)
		} else {
			svc.Containers = append(svc.Containers, mc)
		}
		services[id] = svc
	}
}

// ServiceContainers reads running and stopped containers, including hooks, on every owner.
func (cli *Client) ServiceContainers(ctx context.Context, names ...string) ([]api.Result[[]api.ServiceContainer], error) {
	return onMachines(ctx, cli, nil, func(ctx context.Context) ([]api.ServiceContainer, error) {
		return cli.Docker.ListServiceContainers(ctx, names...)
	})
}
