package dns

import (
	"fmt"

	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/dns"
	"github.com/spf13/cobra"
)

func NewReleaseCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Release the reserved cluster domain.",
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return release(uncli)
		},
	}

	return cmd
}

func release(uncli *cli.CLI) error {
	dir, _ := uncli.Waypost()
	name, err := dns.Release(dir)
	if err != nil {
		return err
	}
	fmt.Printf("Released cluster domain: %s\n", name)
	return nil
}
