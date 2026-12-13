package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"charm.land/lipgloss/v2"
	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/pkg/stringid"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/completion"
	"github.com/psviderski/uncloud/internal/cli/logs"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/psviderski/uncloud/pkg/client/compose"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/psviderski/uncloud/pkg/client/operation"
	"github.com/spf13/cobra"
)

type deployOptions struct {
	composeOptions
	noBuild    bool
	recreate   bool
	skipHealth bool
	yes        bool
}

// NewDeployCommand creates a new command to deploy services from a Compose file.
func NewDeployCommand() *cobra.Command {
	opts := deployOptions{}
	cmd := &cobra.Command{
		Use:   "deploy [FLAGS] [SERVICE...]",
		Short: "Deploy services from a Compose file.",
		RunE: func(cmd *cobra.Command, args []string) error {
			cli.BindEnvToFlag(cmd, "yes", "UNCLOUD_AUTO_CONFIRM")

			uncli := cmd.Context().Value("cli").(*cli.CLI)
			opts.Services = args

			return runDeploy(cmd.Context(), uncli, opts)
		},
		GroupID: "service",
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			return completion.ComposeServices(cmd.Context(), args, toComplete, opts.files, opts.profiles)
		},
	}

	opts.flags(cmd, "build-pull")
	cmd.Flags().BoolVar(&opts.noBuild, "no-build", false,
		"Do not build new images before deploying services.")
	cmd.Flags().BoolVar(&opts.recreate, "recreate", false,
		"Recreate containers even if their configuration and image haven't changed.")
	cmd.Flags().BoolVar(&opts.skipHealth, "skip-health", false,
		"Skip the monitoring period and health checks after starting new containers. Useful for faster emergency "+
			"deployments.\n"+
			"Warning: This may cause downtime if new containers fail to start properly.")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false,
		"Auto-confirm deployment plan. Should be explicitly set when running non-interactively,\n"+
			"e.g., in CI/CD pipelines. [$UNCLOUD_AUTO_CONFIRM]")

	// TODO: Consider adding a filter flag to specify which machines to deploy to but keep the rest running.
	//  Could be useful to test a new version on a subset of machines before rolling out to all.

	return cmd
}

// runDeploy parses the Compose file(s) and deploys the services.
func runDeploy(ctx context.Context, uncli *cli.CLI, opts deployOptions) error {
	project, err := compose.LoadProject(ctx, opts.files, composecli.WithDefaultProfiles(opts.profiles...))
	if err != nil {
		return fmt.Errorf("load compose file(s): %w", err)
	}

	uncli.SetClusterContextIfUnset(compose.ClusterContext(project))

	if len(opts.Services) > 0 {
		// Includes service dependencies by default. This is the default docker compose behavior.
		project, err = project.WithSelectedServices(opts.Services)
		if err != nil {
			return fmt.Errorf("select services: %w", err)
		}
	}

	clusterClient, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer clusterClient.Close()

	if compose.HasCommandSecretRefs(project) {
		fmt.Fprintln(os.Stderr, "Resolving secrets...")
	}
	plan, err := compose.PlanProject(ctx, clusterClient, project, deploy.Options{
		ForceRecreate:     opts.recreate,
		SkipHealthMonitor: opts.skipHealth,
	})
	if err != nil {
		return fmt.Errorf("plan deployment: %w", err)
	}

	if plan.IsEmpty() {
		fmt.Println("Services are up to date.")
		return nil
	}

	fmt.Println(tui.Bold.Underline(true).Render("Deployment plan"))
	fmt.Println()

	directConn := uncli.DirectConnection()
	contextName := uncli.ContextOverrideOrCurrent()
	deployTarget := ""
	if directConn != "" {
		deployTarget = directConn
		fmt.Println(tui.Faint.Render("connection: ") + tui.NameStyle.Render(directConn))
		fmt.Println()
	} else if contextName != "" && len(uncli.Config.Contexts) > 1 {
		// Only show context if there's more than one to avoid unnecessary clutter.
		deployTarget = contextName
		fmt.Println(tui.Faint.Render("context: ") + tui.NameStyle.Render(contextName))
		fmt.Println()
	}

	fmt.Println(plan.Format())

	// Ask for plan confirmation before proceeding with the deployment unless auto-confirmed with --yes.
	if !opts.yes {
		if !tui.IsTerminalAvailable() {
			return errors.New("cannot ask to confirm deployment plan in non-interactive mode, " +
				"use --yes flag or set UNCLOUD_AUTO_CONFIRM=true to auto-confirm")
		}

		title := "Proceed with deployment?"
		// Include the direct connection or context name in the confirmation prompt to avoid accidentally
		// deploying to the wrong cluster.
		if deployTarget != "" {
			isDark := lipgloss.HasDarkBackground(os.Stdin, os.Stdout)
			confirmStyle := tui.ThemeConfirm().Theme(isDark).Focused.Title
			title = "Proceed with deployment to " + tui.NameStyle.Render(deployTarget) + confirmStyle.Render("?")
		}

		confirmed, err := tui.Confirm(ctx, title)
		if err != nil {
			return fmt.Errorf("confirm deployment: %w", err)
		}
		if !confirmed {
			return cli.Cancelled("Deploy cancelled. No changes were made.")
		}
	}

	if !opts.noBuild {
		opts.Args = types.NewMappingWithEquals(opts.buildArgs)
		if err := uncli.BuildForPlan(ctx, clusterClient, project, plan, opts.BuildOptions); err != nil {
			return err
		}
	}

	title := "Deploying"
	if deployTarget != "" {
		title += " to " + tui.NameStyle.Render(deployTarget)
	}
	err = progress.RunWithTitle(ctx, func(ctx context.Context) error {
		if err := plan.Execute(ctx, clusterClient); err != nil {
			return fmt.Errorf("deploy services: %w", err)
		}
		return nil
	}, uncli.ProgressOut(), title)
	if err != nil {
		fmt.Println()
		if ctx.Err() != nil {
			return cli.Cancelled("Deploy interrupted. Some changes may have already been applied. " +
				"Run 'uc deploy' again to finish the deployment.")
		}

		tail := failedContainerLogsTail()
		if hookErr, ok := errors.AsType[*operation.PreDeployHookError](err); ok {
			printFailedContainerLogs(ctx, clusterClient,
				hookErr.ServiceName, hookErr.ContainerID, hookErr.MachineName, tail,
				fmt.Sprintf("Last %d log lines from failed pre-deploy hook:", tail))
			fmt.Println()
		} else if startErr, ok := errors.AsType[*operation.ContainerHealthError](err); ok {
			printFailedContainerLogs(ctx, clusterClient,
				startErr.ServiceName, startErr.ContainerID, startErr.MachineName, tail,
				fmt.Sprintf("Last %d log lines from failed container:", tail))
			fmt.Println()
		}

		return err
	}
	return nil
}

// printFailedContainerLogs fetches the last tail log lines from a container that failed during deployment and prints
// them using the standard log formatter under the provided header.
func printFailedContainerLogs(
	ctx context.Context, cli *client.Client, serviceName, containerID, machineName string, tail int, header string,
) {
	_, ch, err := cli.ServiceLogs(ctx, serviceName, api.ServiceLogsOptions{
		Containers: []string{containerID},
		Machines:   []string{machineName},
		Tail:       tail,
	})
	if err != nil {
		shortCtrID := stringid.TruncateID(containerID)
		fmt.Fprintf(os.Stderr, "Failed to fetch container logs '%s/%s': %v\n", serviceName, shortCtrID, err)
		fmt.Fprintf(os.Stderr, "You can try manually with: uc logs %s/%s\n", serviceName, shortCtrID)
		return
	}

	fmt.Println(tui.BoldRed.Render(header))

	logsEmpty := true
	formatter := logs.NewFormatter([]string{machineName}, []string{serviceName}, false)
	for entry := range ch {
		logsEmpty = false
		formatter.PrintEntry(entry)
	}

	if logsEmpty {
		fmt.Println("<no logs available>")
	}
}

// defaultFailedContainerLogsTail is the default number of recent log lines to print from a failed container to give
// the user immediate context without requiring a follow-up 'uc logs' invocation.
// Overridable via UNCLOUD_FAILED_CONTAINER_LOGS_TAIL.
const defaultFailedContainerLogsTail = 10

// failedContainerLogsTail returns the number of log lines to fetch from a failed container, honouring the
// UNCLOUD_FAILED_CONTAINER_LOGS_TAIL environment variable override when set and valid.
func failedContainerLogsTail() int {
	if v := os.Getenv("UNCLOUD_FAILED_CONTAINER_LOGS_TAIL"); v != "" {
		if tail, err := logs.ParseTail(v); err == nil && (tail == -1 || tail > 0) {
			return tail
		}
	}
	return defaultFailedContainerLogsTail
}
