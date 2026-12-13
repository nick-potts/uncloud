package compose

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/graph"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
)

// PlanProject plans all services against one snapshot of machines and volumes.
func PlanProject(ctx context.Context, cli deploy.Client, project *types.Project, opts deploy.Options) (Plan, error) {
	var plan Plan
	if err := ResolveSecrets(ctx, project); err != nil {
		return plan, fmt.Errorf("resolve secrets: %w", err)
	}
	if err := graph.CheckCycle(project); err != nil {
		return plan, err
	}
	names := project.ServiceNames()
	var serviceSpecs []api.ServiceSpec
	err := project.ForEachService(names, func(name string, _ *types.ServiceConfig) error {
		spec, err := ServiceSpecFromCompose(project, name)
		if err != nil {
			return fmt.Errorf("convert compose service '%s' to service spec: %w", name, err)
		}
		serviceSpecs = append(serviceSpecs, spec)
		return nil
	})
	if err != nil {
		return plan, err
	}

	state, err := scheduler.InspectClusterState(ctx, cli, len(project.Volumes) != 0, names...)
	if err != nil {
		return plan, fmt.Errorf("inspect cluster state: %w", err)
	}
	if len(project.Volumes) > 0 {
		if err := checkExternalVolumesExist(project, state); err != nil {
			return plan, err
		}
		plan.Volumes, err = deploy.PlanVolumes(state, serviceSpecs)
		if err != nil {
			return plan, err
		}
	}

	for _, spec := range serviceSpecs {
		servicePlan, err := deploy.PlanServiceWithState(ctx, cli, state, spec, opts)
		if err != nil {
			return plan, fmt.Errorf("create deployment plan for service '%s': %w", spec.Name, err)
		}

		// Skip no-op (up-to-date) service plans.
		if len(servicePlan.Operations) > 0 {
			plan.Services = append(plan.Services, &servicePlan)
		}
	}

	return plan, nil
}

func checkExternalVolumesExist(project *types.Project, state *scheduler.ClusterState) error {
	var externalNames []string
	for _, v := range project.Volumes {
		if v.External {
			externalNames = append(externalNames, v.Name)
		}
	}

	var notFound []string
	for _, name := range externalNames {
		if !slices.ContainsFunc(state.Machines, func(m *scheduler.Machine) bool {
			return slices.ContainsFunc(m.Volumes, func(vol volume.Volume) bool {
				return vol.Name == name
			})
		}) {
			notFound = append(notFound, fmt.Sprintf("'%s'", name))
		}
	}

	if len(notFound) > 0 {
		return fmt.Errorf("external volumes not found: %s", strings.Join(notFound, ", "))
	}
	return nil
}
