package client

import (
	"context"
	"fmt"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy"
)

// DeployService plans and executes a service change without a preview.
func (cli *Client) DeployService(ctx context.Context, spec api.ServiceSpec) error {
	plan, err := deploy.PlanService(ctx, cli, spec, deploy.Options{})
	if err != nil {
		return fmt.Errorf("create plan: %w", err)
	}
	return plan.Execute(ctx, cli)
}
