package client

import (
	"context"
	"fmt"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
)

// DrainBackend requires a positive reply from every proxy identified at planning.
func (cli *Client) DrainBackend(ctx context.Context, oldID string, replacement api.MachineServiceContainer, proxies []string) error {
	if len(proxies) == 0 {
		return fmt.Errorf("no running Caddy instance confirmed the route")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	for _, id := range proxies {
		group.Go(func() error {
			target := MachineContext(ctx, id)
			ctr := replacement.Container
			reply, err := cli.Caddy.grpc.DrainBackend(target, &pb.DrainBackendRequest{
				ServiceId: ctr.ServiceID(), OldId: oldID, ReplacementId: ctr.ID,
				ReplacementMachine: replacement.MachineID, ReplacementIp: ctr.UncloudNetworkIP().String(),
				ReplacementPorts: ctr.Config.Labels[api.LabelServicePorts],
			})
			if err != nil {
				return fmt.Errorf("verify Caddy on %s: %w", id, err)
			}
			if reply.GetOutcome() != pb.DrainBackendResponse_CONFIRMED {
				return fmt.Errorf("missing Caddy confirmation from %s", id)
			}
			return nil
		})
	}
	return group.Wait()
}
