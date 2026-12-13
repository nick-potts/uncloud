package context

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"charm.land/huh/v2"
	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/spf13/cobra"
)

func NewConnectionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "connection",
		Aliases: []string{"conn"},
		Short:   "Choose a new default connection for the current context.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return selectConnection(cmd.Context(), uncli)
		},
	}
	return cmd
}

func selectConnection(ctx context.Context, uncli *cli.CLI) error {
	if uncli.Config == nil {
		return fmt.Errorf("connection management is not available: Uncloud configuration file is not being used")
	}
	if len(uncli.Config.Contexts) == 0 {
		return fmt.Errorf("no contexts found in Uncloud config (%s)", uncli.Config.Path())
	}

	currentCtxName := uncli.ContextOverrideOrCurrent()
	currentCtx, ok := uncli.Config.Contexts[currentCtxName]
	if !ok {
		return fmt.Errorf("current context '%s' not found", currentCtxName)
	}

	var ids, labels []string
	if currentCtx.WaypostDir != "" {
		entries, err := waypost.LocalAssignments(ctx, currentCtx.WaypostDir)
		if err != nil {
			return fmt.Errorf("list connections: %w", err)
		}
		machines, err := store.DecodeAssignments(entries)
		if err != nil {
			return fmt.Errorf("read machine assignments: %w", err)
		}
		ids = slices.Sorted(maps.Keys(machines))
		if i := slices.Index(ids, currentCtx.Entry); i > 0 {
			ids[0], ids[i] = ids[i], ids[0]
		}
		for _, id := range ids {
			labels = append(labels, fmt.Sprintf("%s (enrolled as %s)", id, machines[id].Name))
		}
	} else {
		for _, conn := range currentCtx.Connections {
			labels = append(labels, conn.String())
		}
	}
	if len(labels) == 0 {
		return fmt.Errorf("no connections found in context '%s'", currentCtxName)
	}

	options := make([]huh.Option[int], len(labels))
	for i, label := range labels {
		options[i] = huh.NewOption(label, i)
	}
	options[0].Key += " (default)"

	var selected int
	form := huh.NewSelect[int]().Title("Select a default connection").Options(options...).Value(&selected)
	if err := form.Run(); err != nil {
		return fmt.Errorf("select connection: %w", err)
	}

	if currentCtx.WaypostDir != "" {
		currentCtx.Entry = ids[selected]
	} else {
		connections := currentCtx.Connections
		first := connections[selected]
		copy(connections[1:], connections[:selected])
		connections[0] = first
	}
	if err := uncli.Config.Save(); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	fmt.Printf("Default connection for context '%s' is now '%s'.\n", currentCtxName, labels[selected])
	return nil
}
