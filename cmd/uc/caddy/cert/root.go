package cert

import "github.com/spf13/cobra"

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cert",
		Short: "Inspect certificates in local Caddy storage.",
	}
	cmd.AddCommand(NewListCommand())
	return cmd
}
