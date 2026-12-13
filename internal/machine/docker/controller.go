package docker

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/pkg/api"
)

const NetworkName = api.DockerNetworkName

// WatchAndSyncContainers publishes this machine's containers when Docker reports a change.
func (s *Service) WatchAndSyncContainers(ctx context.Context, st *store.Store, refreshProfile func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	opts := events.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("type", string(events.ContainerEventType)),
			filters.Arg("label", api.LabelManaged),
			filters.Arg("event", "start"),
			filters.Arg("event", "die"),
			filters.Arg("event", "destroy"),
			filters.Arg("event", "pause"),
			filters.Arg("event", "unpause"),
			filters.Arg("event", "health_status"),
		),
	}
	// Subscribe before the first scan so we don't miss changes during it.
	changes, failures := s.Client.Events(ctx, opts)
	// Docker can drop events. Periodically rebuild the inventory from scratch.
	refresh := time.NewTicker(30 * time.Second)
	defer refresh.Stop()

	var (
		inventory   []api.Replica
		containerID string
	)
	for {
		if containerID == "" {
			refreshProfile()
			current, err := s.ListServiceContainers(ctx)
			if err != nil {
				return err
			}
			inventory = make([]api.Replica, len(current))
			for i, ctr := range current {
				inventory[i] = ctr.Replica()
			}
		} else {
			// Events identify the changed container. Docker decides its current
			// state, including whether it has since been removed.
			ctr, err := s.InspectServiceContainer(ctx, containerID)
			if err != nil && !errdefs.IsNotFound(err) {
				return err
			}
			inventory = slices.DeleteFunc(inventory, func(replica api.Replica) bool {
				return replica.ID == containerID
			})
			if err == nil {
				inventory = append(inventory, ctr.Replica())
			}
		}
		if err := st.PublishContainers(ctx, inventory); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			return fmt.Errorf("Docker event stream ended: %w", err)
		case event := <-changes:
			containerID = event.Actor.ID
		case containerID = <-s.created:
		case <-refresh.C:
			containerID = ""
		}
	}
}
