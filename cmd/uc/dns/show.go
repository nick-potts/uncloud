package dns

import (
	"errors"
	"fmt"

	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/dns"
	"github.com/spf13/cobra"
)

func NewShowCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print the cluster domain name.",
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return show(uncli)
		},
	}

	return cmd
}

func show(uncli *cli.CLI) error {
	dir, _ := uncli.Waypost()
	domain, err := dns.Read(dir)
	if err != nil {
		return err
	}
	if domain.Name == "" {
		return errors.New("no cluster domain configured")
	}
	fmt.Println(domain.Name)
	return nil
}
