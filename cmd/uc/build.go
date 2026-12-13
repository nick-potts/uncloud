package main

import (
	"context"
	"errors"
	"fmt"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	composeapi "github.com/docker/compose/v2/pkg/api"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/completion"
	"github.com/psviderski/uncloud/pkg/client/compose"
	"github.com/spf13/cobra"
)

type composeOptions struct {
	composeapi.BuildOptions
	files, profiles, buildArgs []string
}

func (opts *composeOptions) flags(cmd *cobra.Command, pull string) {
	flags := cmd.Flags()
	flags.StringArrayVar(&opts.buildArgs, "build-arg", nil, "Set a build-time variable. Repeat --build-arg VAR=VALUE for each variable.")
	flags.StringSliceVarP(&opts.files, "file", "f", nil, "One or more Compose files. (default compose.yaml)")
	flags.StringSliceVarP(&opts.profiles, "profile", "p", nil, "One or more Compose profiles to enable.")
	flags.BoolVar(&opts.NoCache, "no-cache", false, "Do not use cache when building images.")
	flags.BoolVar(&opts.Pull, pull, false, "Always attempt to pull newer versions of base images before building.")
}

type buildOptions struct {
	composeOptions
	pushCluster bool
	machines    []string
}

// NewBuildCommand creates a new command to build images for services from a Compose file.
func NewBuildCommand() *cobra.Command {
	opts := buildOptions{}
	cmd := &cobra.Command{
		Use:   "build [FLAGS] [SERVICE...]",
		Short: "Build services from a Compose file.",
		Long: `Build images for services from a Compose file using local Docker.

By default, built images remain on the local Docker host. Use --push to upload them
to cluster machines or --push-registry to upload them to external registries.`,
		Example: `  # Build all services that have a build section in compose.yaml.
  uc build

  # Build specific services that have a build section.
  uc build web api

  # Build services and push images to all cluster machines or service x-machines if specified.
  uc build --push

  # Build services and push images to specific machines.
  uc build --push -m machine1,machine2

  # Build services and push images to external registries (e.g., Docker Hub).
  uc build --push-registry

  # Build services with build arguments, pull newer base images before building, and don't use cache.
  uc build --build-arg NODE_VERSION=24 --build-arg ENV=production --no-cache --pull`,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			opts.Services = args

			return runBuild(cmd.Context(), uncli, opts)
		},
		GroupID: "service",
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			return completion.ComposeServices(cmd.Context(), args, toComplete, opts.files, opts.profiles)
		},
	}

	opts.flags(cmd, "pull")
	cmd.Flags().BoolVar(&opts.Check, "check", false,
		"Check the build configuration for services without building them.")
	cmd.Flags().BoolVar(&opts.Deps, "deps", false,
		"Also build services declared as dependencies of the selected services.")
	cmd.Flags().StringSliceVarP(&opts.machines, "machine", "m", nil,
		"Machine names or IDs to push the built images to (requires --push).\n"+
			"Can be specified multiple times or as a comma-separated list. (default is all machines or x-machines)")
	cmd.Flags().BoolVar(&opts.pushCluster, "push", false,
		"Upload the built images to cluster machines after building.\n"+
			"Use --machine to specify which machines. (default is all machines)")
	cmd.Flags().BoolVar(&opts.Push, "push-registry", false,
		"Upload the built images to external registries (e.g., Docker Hub) after building.")

	completion.MachinesFlag(cmd)

	return cmd
}

// runBuild parses the Compose file(s) and builds the images for selected services.
func runBuild(ctx context.Context, uncli *cli.CLI, opts buildOptions) error {
	// Validate push flags.
	if opts.pushCluster && opts.Push {
		return fmt.Errorf("cannot specify both --push and --push-registry: choose one push target")
	}

	project, err := compose.LoadProject(ctx, opts.files, composecli.WithDefaultProfiles(opts.profiles...))
	if err != nil {
		return fmt.Errorf("load compose file(s): %w", err)
	}

	uncli.SetClusterContextIfUnset(compose.ClusterContext(project))

	servicesToBuild, err := cli.ServicesThatNeedBuild(project, opts.Services, opts.Deps)
	if err != nil {
		return fmt.Errorf("determine services to build: %w", err)
	}
	if len(servicesToBuild) == 0 {
		fmt.Println("No services to build.")
		return nil
	}

	opts.Args = types.NewMappingWithEquals(opts.buildArgs)
	if err := cli.BuildServices(ctx, project, opts.BuildOptions); err != nil || !opts.pushCluster {
		return err
	}

	cluster, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer cluster.Close()

	machines := cli.ExpandCommaSeparatedValues(opts.machines)
	var errs []error
	for _, s := range servicesToBuild {
		targets := machines
		if len(machines) == 0 {
			targets, _ = s.Extensions[compose.MachinesExtensionKey].(compose.MachinesSource)
		} else if len(machines) == 1 && machines[0] == "all" {
			targets = nil
		}
		if err := uncli.PushBuiltImage(ctx, cluster, s, targets); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
