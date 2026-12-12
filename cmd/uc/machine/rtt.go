package machine

import (
	"context"
	"fmt"
	"sort"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/spf13/cobra"
)

func NewRTTCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rtt",
		Short: "Show round-trip times between machines.",
		Long: `Show round-trip times between machines.

Show the current estimate for each connected Iroh path.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return rtt(cmd.Context(), uncli)
		},
	}
	return cmd
}

func rtt(ctx context.Context, uncli *cli.CLI) error {
	client, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer client.Close()

	resp, err := client.InspectMachines(ctx, nil)
	if err != nil {
		return fmt.Errorf("inspect machines: %w", err)
	}

	machineNames := make(map[string]string)
	for _, r := range resp {
		machineNames[r.Machine.Id] = r.Machine.Name
		if r.Err != nil {
			tui.PrintWarning(fmt.Sprintf("failed to inspect machine '%s': %s", r.Machine.Name, r.Err))
		}
	}

	type row struct {
		machine string
		peer    string
		rtt     time.Duration
	}
	var rows []row

	for _, m := range resp {
		if m.Err != nil {
			continue
		}
		for peerID, stats := range m.Value.Rtts {
			peerName := peerID
			if name, ok := machineNames[peerID]; ok {
				peerName = name
			}
			rows = append(rows, row{
				machine: m.Machine.Name,
				peer:    peerName,
				rtt:     stats.AsDuration(),
			})
		}
	}

	// Sort by machine name then peer name.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].machine == rows[j].machine {
			return rows[i].peer < rows[j].peer
		}
		return rows[i].machine < rows[j].machine
	})

	// Print table.
	t := tui.NewTable()
	t.Headers("MACHINE", "PEER", "IROH RTT")

	for _, r := range rows {
		t.Row(r.machine, r.peer, tui.FormatRTT(r.rtt))
	}

	lipgloss.Println(t)
	return nil
}
