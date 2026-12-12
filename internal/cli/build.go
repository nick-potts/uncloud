package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/flags"
	composeapi "github.com/docker/compose/v2/pkg/api"
	composev2 "github.com/docker/compose/v2/pkg/compose"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/psviderski/uncloud/pkg/client/compose"
)

// BuildServices builds the selected images using the operator's Docker engine.
func BuildServices(ctx context.Context, project *composetypes.Project, opts composeapi.BuildOptions) error {
	dockerCli, err := command.NewDockerCli()
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	// Initialise the Docker CLI with default options.
	if err = dockerCli.Initialize(flags.NewClientOptions()); err != nil {
		return fmt.Errorf("initialise docker client: %w", err)
	}

	return composev2.NewComposeService(dockerCli).Build(ctx, project, opts)
}

// BuildForPlan builds only what the approved plan will create. Services can
// share an image, so push it once across all their destinations.
func (cli *CLI) BuildForPlan(ctx context.Context, cluster *client.Client, project *composetypes.Project,
	plan compose.Plan, opts composeapi.BuildOptions,
) error {
	targets := plan.ImageTargets()
	opts.Services = nil
	for _, name := range project.ServiceNames() {
		s := project.Services[name]
		if s.Build != nil && len(targets[s.Image]) > 0 {
			opts.Services = append(opts.Services, name)
		}
	}
	if len(opts.Services) == 0 {
		return nil
	}
	if err := BuildServices(ctx, project, opts); err != nil {
		return fmt.Errorf("build services: %w", err)
	}
	for _, name := range opts.Services {
		s := project.Services[name]
		if machines := targets[s.Image]; len(machines) > 0 {
			if err := cli.PushBuiltImage(ctx, cluster, s, machines); err != nil {
				return err
			}
			delete(targets, s.Image)
		}
	}
	return nil
}

// PushBuiltImage sends one local image to the selected machines. An explicit
// build --push without selectors distributes to the whole network.
func (cli *CLI) PushBuiltImage(ctx context.Context, cluster *client.Client, service composetypes.ServiceConfig, machines []string) error {
	opts := client.PushImageOptions{Machines: machines, AllMachines: len(machines) == 0}
	title := fmt.Sprintf("Pushing image %s to cluster", lipgloss.NewStyle().Bold(true).Render(service.Image))
	return progress.RunWithTitle(ctx, func(ctx context.Context) error {
		if err := cluster.PushImage(ctx, service.Image, opts); err != nil {
			return fmt.Errorf("push image %q for service %q: %w", service.Image, service.Name, err)
		}
		return nil
	}, cli.ProgressOut(), title)
}

// ServicesThatNeedBuild returns a list of services that require building.
// deps indicates whether to include services that are dependencies of the selected services.
// Implementation is based on the logic from docker/compose/v2/pkg/compose/build.go.
func ServicesThatNeedBuild(
	project *composetypes.Project, selectedServices []string, deps bool,
) ([]composetypes.ServiceConfig, error) {
	servicesToBuild := make([]composetypes.ServiceConfig, 0, len(project.Services))

	var policy composetypes.DependencyOption = composetypes.IgnoreDependencies
	if deps {
		policy = composetypes.IncludeDependencies
	}

	// Compose builds the transitive service: contexts even without --deps.
	if len(selectedServices) == 0 {
		selectedServices = project.ServiceNames()
	}
	selectedServices = slices.Clone(selectedServices)
	for i := 0; i < len(selectedServices); i++ {
		name := selectedServices[i]
		s, ok := project.Services[name]
		if !ok {
			s = project.DisabledServices[name]
		}
		if s.Build == nil {
			continue
		}
		for _, target := range s.Build.AdditionalContexts {
			if dep, ok := strings.CutPrefix(target, composetypes.ServicePrefix); ok && !slices.Contains(selectedServices, dep) {
				selectedServices = append(selectedServices, dep)
			}
		}
	}
	// Some build dependencies we just introduced may not be enabled, enable them.
	var err error
	if project, err = project.WithServicesEnabled(selectedServices...); err != nil {
		return nil, err
	}
	if project, err = project.WithSelectedServices(selectedServices); err != nil {
		return nil, err
	}

	err = project.ForEachService(selectedServices, func(serviceName string, service *composetypes.ServiceConfig) error {
		if service.Build != nil {
			servicesToBuild = append(servicesToBuild, *service)
		}
		return nil
	}, policy)
	if err != nil {
		return nil, err
	}

	return servicesToBuild, nil
}
