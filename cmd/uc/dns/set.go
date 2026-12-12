package dns

import (
	"fmt"

	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/internal/dns"
	"github.com/spf13/cobra"
)

func NewSetCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set DOMAIN_NAME",
		Args:  cobra.ExactArgs(1),
		Short: "Set or unset an externally managed cluster domain (EXPERIMENTAL).",
		Long: "EXPERIMENTAL: Set the cluster domain used to generate ingress hostnames for services.\n" +
			"Configure wildcard DNS records for this domain with your DNS provider. " +
			"Uncloud will not create, verify, update, or delete external DNS records.\n" +
			"Pass an empty string to unset a manually set domain. " +
			"Use 'uc dns release' to release a domain reserved in Uncloud DNS. " +
			"Setting or unsetting the domain does not change existing service hostnames.",
		Example: "  uc dns set apps.example.com\n  uc dns set \"\"",
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return set(uncli, args[0])
		},
	}

	return cmd
}

func set(uncli *cli.CLI, name string) error {
	dir, _ := uncli.Waypost()
	tui.PrintWarning("Setting an externally managed cluster domain is experimental.")
	if err := dns.Set(dir, name); err != nil {
		return err
	}
	if name == "" {
		fmt.Println("Unset cluster domain. External DNS records have not been changed.")
		return nil
	}
	fmt.Printf("Set cluster domain: %s\n", name)
	fmt.Println("DNS is managed externally. " +
		"Configure wildcard DNS records pointing to machines running the Caddy service.")
	return nil
}
