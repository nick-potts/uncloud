package dns

import (
	"context"
	"errors"
	"fmt"

	"github.com/psviderski/uncloud/cmd/uc/caddy"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/spf13/cobra"
)

const DefaultUncloudDNSAPIEndpoint = "https://dns.uncloud.run/v1"

type reserveOptions struct {
	endpoint string
}

func NewReserveCommand() *cobra.Command {
	opts := reserveOptions{}

	cmd := &cobra.Command{
		Use:   "reserve",
		Short: "Reserve a cluster domain in Uncloud DNS.",
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return reserve(cmd.Context(), uncli, opts)
		},
	}

	cmd.Flags().StringVar(&opts.endpoint, "endpoint", DefaultUncloudDNSAPIEndpoint,
		"API endpoint for the Uncloud DNS service.")

	return cmd
}

func reserve(ctx context.Context, uncli *cli.CLI, opts reserveOptions) error {
	clusterClient, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer clusterClient.Close()

	domain, err := clusterClient.ReserveDomain(ctx, opts.endpoint)
	if err != nil {
		return err
	}

	fmt.Printf("Reserved cluster domain: %s\n", domain)

	err = caddy.UpdateDomainRecords(ctx, clusterClient, uncli.ProgressOut())
	if errors.Is(err, api.ErrNotFound) {
		fmt.Println("Deploy the Caddy reverse proxy service ('uc caddy deploy') to enable internet access " +
			"to your services via the reserved or your custom domain.")
		return nil
	}
	return err
}
