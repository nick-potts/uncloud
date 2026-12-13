package deploy

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/secret"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
	"github.com/psviderski/uncloud/pkg/client/operation"
)

// Options controls how a rolling deployment replaces containers.
type Options struct {
	// ForceRecreate indicates whether all containers should be recreated during the deployment,
	// regardless of whether their specifications have changed.
	ForceRecreate bool
	// SkipHealthMonitor skips the monitoring period and health checks for faster emergency deployments.
	SkipHealthMonitor bool
}

func (opts Options) plan(state *scheduler.ClusterState, svc *api.Service, spec api.ServiceSpec) (ServicePlan, error) {
	if spec.Mode != api.ServiceModeReplicated && spec.Mode != api.ServiceModeGlobal {
		return ServicePlan{}, fmt.Errorf("unsupported service mode: '%s'", spec.Mode)
	}

	plan, err := newEmptyServicePlan(svc, spec)
	if err != nil {
		return plan, err
	}
	machines, err := state.EligibleMachines(spec.Placement, spec.MountedDockerVolumes())
	if err != nil {
		return plan, err
	}

	var containers []api.MachineServiceContainer
	if svc != nil {
		containers = svc.Containers
	}

	// Each placement takes the containers it needs. Remove any leftovers, including
	// containers on machines that no longer match the placement.
	var remaining map[string][]api.ServiceContainer
	if spec.Mode == api.ServiceModeReplicated {
		remaining = opts.planReplicated(&plan, containers, machines)
	} else {
		remaining = containersByMachine(containers)
		for _, m := range machines {
			opts.planGlobal(&plan, m.Info, remaining[m.Info.Id])
			delete(remaining, m.Info.Id)
		}
	}

	machineNames := make(map[string]string, len(state.Machines))
	for _, m := range state.Machines {
		machineNames[m.Info.Id] = m.Info.Name
	}
	for machineID, leftovers := range remaining {
		for _, c := range leftovers {
			plan.remove(machineID, machineNames[machineID], c)
		}
	}

	if err := plan.assignReplacements(containers, state); err != nil {
		return plan, err
	}
	if ops := plan.preDeployOperations(state, svc); len(ops) > 0 {
		plan.Operations = append(ops, plan.Operations...)
	}
	return plan, nil
}

// assignReplacements finds the replica that must be ready before removing each healthy container.
func (plan *ServicePlan) assignReplacements(
	containers []api.MachineServiceContainer, state *scheduler.ClusterState,
) error {
	if plan.IsNewService && plan.Spec.Name != api.CaddyServiceName {
		return nil
	}

	// Start with the existing containers that will stay in service for the whole deployment.
	retiring := plan.retiringContainerIDs()
	backends := make(map[string]*operation.Backend)
	var lastBackend *operation.Backend
	for _, c := range containers {
		if retiring[c.Container.ID] {
			continue
		}
		lastBackend = &operation.Backend{
			MachineID:   c.MachineID,
			MachineName: c.MachineName,
			ID:          c.Container.ID,
			Spec:        plan.Spec,
			Proxies:     state.Proxies,
		}
		backends[c.MachineID] = lastBackend
	}

	// A removal can use the result of an earlier run, but never a later one.
	for _, op := range plan.Operations {
		switch op := op.(type) {
		case *operation.RunContainerOperation:
			op.Result.Proxies = state.Proxies
			lastBackend = &op.Result
			backends[op.MachineID] = lastBackend
		case *operation.RemoveContainerOperation:
			if !op.Container.Healthy() {
				continue
			}
			op.Replacement = cmp.Or(backends[op.MachineID], lastBackend)
			if op.Replacement == nil {
				return fmt.Errorf("no replacement for healthy container %s", op.Container.ID)
			}
		}
	}

	if plan.Spec.Name == api.CaddyServiceName {
		// Subsequent services use the Caddy instances left by this plan.
		state.Proxies = slices.Sorted(maps.Keys(backends))

		// Grant once for the whole placement before the first Caddy starts.
		// An interrupted deploy keeps that intent until the next deployment.
		var ids, names []string
		if plan.Spec.SharesCaddyCertificates() {
			ids = state.Proxies
			for _, id := range ids {
				name, _ := state.MachineName(id)
				names = append(names, name)
			}
		}
		for _, machine := range state.Machines {
			if machine.Info.CaddyIngress != slices.Contains(ids, machine.Info.Id) {
				op := &operation.SetCaddyIngress{MachineIDs: ids, MachineNames: names}
				plan.Operations = append([]operation.Operation{op}, plan.Operations...)
				break
			}
		}
	}
	return nil
}

func (plan *ServicePlan) retiringContainerIDs() map[string]bool {
	ids := make(map[string]bool)
	for _, op := range plan.Operations {
		switch op := op.(type) {
		case *operation.RemoveContainerOperation:
			ids[op.Container.ID] = true
		case *operation.RunContainerOperation:
			if op.Replaces != nil {
				ids[op.Replaces.ID] = true
			}
		}
	}
	return ids
}

func containersByMachine(containers []api.MachineServiceContainer) map[string][]api.ServiceContainer {
	byMachine := make(map[string][]api.ServiceContainer)
	for _, c := range containers {
		byMachine[c.MachineID] = append(byMachine[c.MachineID], c.Container)
	}
	return byMachine
}

// planReplicated spreads replicas across eligible machines and returns the containers left over.
func (opts Options) planReplicated(
	plan *ServicePlan, containers []api.MachineServiceContainer, machines []*scheduler.Machine,
) map[string][]api.ServiceContainer {
	// Randomise the order of machines with equal preference.
	rand.Shuffle(len(machines), func(i, j int) {
		machines[i], machines[j] = machines[j], machines[i]
	})

	reusableByMachine := make(map[string]int)
	reusable := make(map[string]ContainerSpecStatus)
	for _, c := range containers {
		status := opts.replicaStatus(c.Container, plan.Spec)
		if status != ContainerNeedsRecreate {
			reusable[c.Container.ID] = status
			reusableByMachine[c.MachineID]++
		}
	}

	// Prefer a running container to one left in the created state by an interrupted deployment.
	rank := func(c api.MachineServiceContainer) int {
		if _, ok := reusable[c.Container.ID]; !ok {
			return 2
		}
		if !c.Container.State.Running {
			return 1
		}
		return 0
	}
	slices.SortFunc(containers, func(a, b api.MachineServiceContainer) int {
		return rank(a) - rank(b)
	})

	// Prefer machines with the most reusable containers, then machines with existing containers.
	remaining := containersByMachine(containers)
	slices.SortFunc(machines, func(a, b *scheduler.Machine) int {
		first, second := a.Info.Id, b.Info.Id
		if reusableByMachine[first] > 0 || reusableByMachine[second] > 0 {
			return reusableByMachine[second] - reusableByMachine[first]
		}
		return len(remaining[second]) - len(remaining[first])
	})

	// Distribute replicas round-robin, reusing containers first.
	for i := 0; i < int(plan.Spec.Replicas); i++ {
		machine := machines[i%len(machines)].Info
		available := remaining[machine.Id]
		if len(available) == 0 {
			opts.place(plan, machine, nil, ContainerNeedsRecreate)
			continue
		}

		current := &available[0]
		remaining[machine.Id] = available[1:]
		status := cmp.Or(reusable[current.ID], ContainerNeedsRecreate)
		opts.place(plan, machine, current, status)
	}
	return remaining
}

func (opts Options) replicaStatus(c api.ServiceContainer, spec api.ServiceSpec) ContainerSpecStatus {
	if opts.ForceRecreate || c.State.Paused {
		return ContainerNeedsRecreate
	}
	if c.State.Running {
		return EvalContainerChange(c, spec)
	}

	// A lost create reply can leave a container waiting for its first start.
	// Resume it only if the spec matches and starting it won't bypass a required stop.
	if c.State.Status != "created" || EvalContainerChange(c, spec) != ContainerUpToDate {
		return ContainerNeedsRecreate
	}
	if determineUpdateOrder(c, spec) != api.UpdateOrderStartFirst {
		return ContainerNeedsRecreate
	}
	return ContainerUpToDate
}

// Global services keep one running match per machine. Otherwise replace
// the first running container and clean up leftovers from interrupted runs.
func (opts Options) planGlobal(plan *ServicePlan, m *pb.MachineInfo, containers []api.ServiceContainer) {
	var selected *api.ServiceContainer
	status := ContainerNeedsRecreate
	for i := range containers {
		c := &containers[i]
		if !c.State.Running {
			continue
		}
		if selected == nil {
			selected = c
		}
		if !opts.ForceRecreate && !c.State.Paused {
			status = EvalContainerChange(*c, plan.Spec)
			if status != ContainerNeedsRecreate {
				selected = c
				break
			}
		}
	}

	if selected != nil && status == ContainerNeedsRecreate {
		// Free conflicting ports held by other running copies before replacement.
		for _, c := range containers {
			if c.ID == selected.ID || !c.State.Running {
				continue
			}
			ports, err := c.ConflictingServicePorts(plan.Spec.Ports)
			if err != nil || len(ports) > 0 {
				plan.Operations = append(plan.Operations, &operation.StopContainerOperation{
					ServiceName:     c.ServiceSpec.Name,
					ContainerID:     c.ID,
					MachineID:       m.Id,
					MachineName:     m.Name,
					StopGracePeriod: plan.Spec.Container.StopGracePeriod,
				})
			}
		}
	}
	opts.place(plan, m, selected, status)
	for i := range containers {
		if &containers[i] != selected {
			plan.remove(m.Id, m.Name, containers[i])
		}
	}
}

func (opts Options) place(plan *ServicePlan, m *pb.MachineInfo, current *api.ServiceContainer, status ContainerSpecStatus) {
	run := &operation.RunContainerOperation{
		ServiceID:         plan.ServiceID,
		Spec:              plan.Spec,
		MachineID:         m.Id,
		MachineName:       m.Name,
		SkipHealthMonitor: opts.SkipHealthMonitor,
	}
	if current != nil {
		switch status {
		case ContainerUpToDate:
			if current.State.Running {
				return
			}
			run.CreatedID = current.ID
		case ContainerNeedsUpdate:
			plan.Operations = append(plan.Operations, &operation.UpdateContainerOperation{
				MachineID:   m.Id,
				MachineName: m.Name,
				Container:   *current,
				Options:     ContainerUpdateOptions(*current, plan.Spec),
			})
			return
		default:
			run.Replaces = current
			run.Order = determineUpdateOrder(*current, plan.Spec)
		}
	}
	plan.Operations = append(plan.Operations, run)
}

func (plan *ServicePlan) remove(id, name string, c api.ServiceContainer) {
	plan.Operations = append(plan.Operations, &operation.RemoveContainerOperation{
		MachineID:       id,
		MachineName:     name,
		Container:       c,
		StopGracePeriod: plan.Spec.Container.StopGracePeriod,
	})
}

// determineUpdateOrder determines the update order for replacing a container based on the service spec
// and current container state. The order can be explicitly set in UpdateConfig, or automatically determined:
// - If the user explicitly set order, respect it
// - Services with port conflicts require stop-first (ports must be freed first)
// - Single-replica services with data volumes default to stop-first (prevents data corruption)
// - Multi-replica services use start-first (concurrent access already happening)
// - All other services default to start-first (minimizes downtime)
func determineUpdateOrder(oldContainer api.ServiceContainer, spec api.ServiceSpec) string {
	// User explicitly set order - respect it
	if spec.UpdateConfig.Order != "" {
		return spec.UpdateConfig.Order
	}

	// Port conflicts require stop-first
	conflictingPorts, err := oldContainer.ConflictingServicePorts(spec.Ports)
	if err != nil || len(conflictingPorts) > 0 {
		return api.UpdateOrderStopFirst
	}

	// Single-replica services with data volumes default to stop-first to prevent data corruption.
	// Multi-replica services already have concurrent access, so start-first is safe.
	if spec.Replicas <= 1 && len(spec.MountedDockerVolumes()) > 0 {
		return api.UpdateOrderStopFirst
	}

	// Default: start-first for minimal downtime
	return api.UpdateOrderStartFirst
}

// preDeployOperations returns operations for the pre-deploy hook if the spec has one and the plan updates the service.
// It prepends removals for previous hook containers, followed by a RunPreDeployOperation on the same
// machine as the first run/replace operation.
func (plan *ServicePlan) preDeployOperations(state *scheduler.ClusterState, svc *api.Service) []operation.Operation {
	if plan.Spec.PreDeploy == nil {
		return nil
	}

	var run *operation.RunContainerOperation
	for _, op := range plan.Operations {
		if run, _ = op.(*operation.RunContainerOperation); run != nil {
			break
		}
	}
	if run == nil {
		return nil
	}

	var ops []operation.Operation

	// Retain the owner from the plan even if the old hook has already exited.
	if svc != nil {
		for _, c := range svc.HookContainers {
			name, _ := state.MachineName(c.MachineID)
			ops = append(ops, &operation.RemoveContainerOperation{
				MachineID:   c.MachineID,
				MachineName: name,
				Container:   c.Container,
			})
		}
	}
	ops = append(ops, &operation.RunPreDeployOperation{
		ServiceID:   plan.ServiceID,
		Spec:        plan.Spec,
		MachineID:   run.MachineID,
		MachineName: run.MachineName,
	})

	return ops
}

// newEmptyServicePlan creates a new empty plan for a service deployment with initialised service ID and name.
func newEmptyServicePlan(svc *api.Service, spec api.ServiceSpec) (ServicePlan, error) {
	plan := ServicePlan{
		Spec: spec,
	}

	// Generate a new service ID for the initial service deployment if it doesn't exist yet.
	if svc != nil {
		plan.ServiceID = svc.ID
		plan.ServiceName = svc.Name
	} else {
		plan.IsNewService = true
		var err error
		plan.ServiceID, err = secret.NewID()
		if err != nil {
			return plan, fmt.Errorf("generate service ID: %w", err)
		}
		plan.ServiceName = spec.Name
	}

	return plan, nil
}
