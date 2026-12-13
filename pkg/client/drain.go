package client

import (
	"context"
	"fmt"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
)

// DrainBackend waits for every Caddy instance in the deployment plan to confirm the replacement.
func (cli *Client) DrainBackend(
	ctx context.Context, oldID string, replacement api.MachineServiceContainer, proxies []string,
) error {
	if len(proxies) == 0 {
		return fmt.Errorf("no running Caddy instance confirmed the route")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	ctr := replacement.Container
	req := &pb.DrainBackendRequest{
		ServiceId:          ctr.ServiceID(),
		OldId:              oldID,
		ReplacementId:      ctr.ID,
		ReplacementMachine: replacement.MachineID,
		ReplacementIp:      ctr.UncloudNetworkIP().String(),
		ReplacementPorts:   ctr.Config.Labels[api.LabelServicePorts],
	}

	group, ctx := errgroup.WithContext(ctx)
	for _, id := range proxies {
		group.Go(func() error {
			reply, err := cli.Caddy.grpc.DrainBackend(MachineContext(ctx, id), req)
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
