package machine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/tree"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/container"
	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/completion"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/spf13/cobra"
)

type removeOptions struct {
	noReset bool
	yes     bool
}

func NewRmCommand() *cobra.Command {
	opts := removeOptions{}

	cmd := &cobra.Command{
		Use:     "rm MACHINE",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a machine from a cluster and reset it.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return remove(cmd.Context(), uncli, args[0], opts)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return completion.Machines(cmd.Context(), uncli, args, toComplete)
		},
	}

	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false,
		"Do not prompt for confirmation before removing the machine.")
	cmd.Flags().BoolVar(&opts.noReset, "no-reset", false,
		"Do not reset the machine after removing it from the cluster. This will leave all containers and data intact.")

	return cmd
}

func remove(ctx context.Context, uncli *cli.CLI, nameOrID string, opts removeOptions) error {
	client, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer func() {
		if client != nil {
			client.Close()
		}
	}()

	// Verify the machine exists in the cluster.
	member, err := client.InspectMachine(ctx, nameOrID)
	if err != nil {
		return fmt.Errorf("inspect machine '%s': %w", nameOrID, err)
	}
	m := member.Machine

	// This is used for calls that need to run directly on that machine.
	rmCtx := client.MachineContext(ctx, m.Id)

	dir, entry := uncli.Waypost()
	if dir == "" {
		return fmt.Errorf("removing a member requires the operator directory")
	}
	if entry == m.Id {
		allMachines, err := client.ListMachines(ctx, nil)
		if err != nil {
			return fmt.Errorf("list machines: %w", err)
		}
		entry = ""
		for _, other := range allMachines {
			if other.Machine.Id != m.Id && other.State == pb.MachineMember_UP {
				entry = other.Machine.Id
				break
			}
		}
		if len(allMachines) > 1 && (dir == "" || entry == "") {
			return fmt.Errorf("connect through another machine before removing %q", m.Name)
		}
	}

	// TODO: mark the machine as being removed and unschedulable when this is possible to prevent new containers
	//  from being scheduled on it while the removal is in progress.

	reset := !opts.noReset
	var containers []api.ServiceContainer
	reachable := false
	if reset {
		// Check if the machine is up and has service containers.
		machineContainers, err := client.Docker.ListServiceContainers(rmCtx)
		if err == nil {
			reachable = true
			containers = slices.DeleteFunc(machineContainers, api.ServiceContainer.IsHook)
			if len(containers) > 0 {
				plural := ""
				if len(containers) > 1 {
					plural = "s"
				}
				fmt.Printf("Found %d service container%s on machine '%s':\n", len(containers), plural, m.Name)
				lipgloss.Println(formatContainerTree(containers))
				fmt.Println()
				fmt.Println("This will remove all service containers from the machine, remove it from the cluster, " +
					"and reset it to the uninitialised state.")
			} else {
				fmt.Printf("No service containers found on machine '%s'.\n", m.Name)
				fmt.Println("This will remove the machine from the cluster and reset it to the uninitialised state.")
			}
		} else {
			fmt.Printf("This will remove machine '%s' from the cluster without resetting it as it's unreachable.\n",
				m.Name)
		}
	} else {
		fmt.Printf("This will remove machine '%s' from the cluster without resetting it.\n", m.Name)
	}

	if !opts.yes {
		confirmed, err := tui.Confirm(ctx, "")
		if err != nil {
			return fmt.Errorf("confirm removal: %w", err)
		}
		if !confirmed {
			return cli.Cancelled("Cancelled. Machine was not removed.")
		}
	}

	if reset && len(containers) > 0 {
		err = progress.RunWithTitle(ctx, func(ctx context.Context) error {
			return removeContainers(ctx, client, m, containers)
		}, uncli.ProgressOut(), "Removing containers")
		if err != nil {
			return fmt.Errorf("remove containers: %w", err)
		}
		fmt.Println()
	}

	// Initiate reset before removing the machine from the cluster to stop it from updating the cluster store.
	// This is still optimistic as Reset only triggers the reset process that runs asynchronously.
	if reset && reachable {
		_, err = client.MachineClient.Reset(rmCtx, &pb.ResetRequest{})
		if err != nil {
			tui.PrintWarning(fmt.Sprintf("Failed to reset machine: %v\n", err))
		} else {
			fmt.Println("Machine reset initiated and will complete in the background.")
		}
	}

	client.Close()
	client = nil
	if _, err := waypost.Remove(ctx, dir, m.Id); err != nil {
		return fmt.Errorf("remove machine from invitation: %w", err)
	}
	if entry != "" {
		visit, err := waypost.Visit(ctx, dir, entry)
		if err != nil {
			return fmt.Errorf("publish removal through %s: %w", entry, err)
		}
		visit.Close()
	}
	fmt.Printf("Machine '%s' removed from the cluster.\n", m.Name)

	// Remove the connection to the machine from the uncloud config if it exists.
	if uncli.Config != nil {
		contextName := uncli.ContextOverrideOrCurrent()
		if context, ok := uncli.Config.Contexts[contextName]; ok {
			for i, c := range context.Connections {
				if c.MachineID == m.Id {
					context.Connections = slices.Delete(context.Connections, i, i+1)
					break
				}
			}
			for i, c := range context.Connections {
				if c.MachineID == entry {
					context.SetDefaultConnection(i)
					break
				}
			}
			if err := uncli.Config.Save(); err != nil {
				return fmt.Errorf("save config: %w", err)
			}
		}
	}

	// TODO: If Caddy was running on this machine and a cluster domain is reserved,
	//  let the user know that the DNS records should be updated.

	return nil
}

// formatContainerTree formats a list of containers grouped by service as a tree structure.
func formatContainerTree(containers []api.ServiceContainer) string {
	if len(containers) == 0 {
		return ""
	}

	// Group containers by service.
	serviceContainers := make(map[string][]api.ServiceContainer)
	for _, ctr := range containers {
		serviceName := ctr.ServiceName()
		serviceContainers[serviceName] = append(serviceContainers[serviceName], ctr)
	}

	// Build tree output.
	var output []string
	serviceNames := slices.Sorted(maps.Keys(serviceContainers))
	for _, serviceName := range serviceNames {
		ctrs := serviceContainers[serviceName]
		mode := ctrs[0].ServiceMode()

		// Format a tree for the service with its containers.
		plural := ""
		if len(ctrs) > 1 {
			plural = "s"
		}
		t := tree.Root(fmt.Sprintf("• %s (%s, %d container%s)", serviceName, mode, len(ctrs), plural)).
			EnumeratorStyle(lipgloss.NewStyle().MarginLeft(2).MarginRight(1))

		// Add containers as children.
		for _, ctr := range ctrs {
			state, _ := ctr.HumanState()
			info := fmt.Sprintf("%s • %s • %s", ctr.Name, tui.FormatImage(ctr.Config.Image, tui.NoStyle), state)
			t.Child(info)
		}

		output = append(output, t.String())
	}

	return strings.Join(output, "\n")
}

// removeContainers removes the given service containers from the machine.
func removeContainers(ctx context.Context, client api.ContainerClient, machine *pb.MachineInfo, containers []api.ServiceContainer) error {
	errs := make([]error, len(containers))
	var wg sync.WaitGroup
	for i, c := range containers {
		wg.Go(func() {
			owner := client.OnMachine(machine.Id, machine.Name, c.ServiceName())
			if err := owner.StopContainer(ctx, c.ID, container.StopOptions{}); err != nil && !errors.Is(err, api.ErrNotFound) {
				errs[i] = fmt.Errorf("stop container '%s': %w", c.ID, err)
			}
			if err := owner.RemoveContainer(ctx, c.ID, container.RemoveOptions{RemoveVolumes: true}); err != nil && !errors.Is(err, api.ErrNotFound) {
				errs[i] = errors.Join(errs[i], fmt.Errorf("remove container '%s': %w", c.ID, err))
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
