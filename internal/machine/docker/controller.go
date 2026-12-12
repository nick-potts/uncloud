package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/psviderski/uncloud/internal/machine/store"
)

const (
	NetworkName = "uncloud"
	// EventsDebounceInterval defines how long to wait before processing the next Docker event. Multiple events
	// occurring within this window will be processed together as a single event to prevent system overload.
	EventsDebounceInterval = 100 * time.Millisecond
	// SyncInterval defines a regular interval to sync containers to the cluster store.
	SyncInterval = 30 * time.Second
)

// Arm the stream first. Reopening it after a daemon restart also refreshes
// the machine version. A slow sync coalesces events without a sender goroutine.
func (s *Service) WatchAndSyncContainers(ctx context.Context, st *store.Store, refreshProfile func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	opts := events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("scope", "local"), filters.Arg("type", string(events.ContainerEventType)),
	)}
	changes, failures := s.Client.Events(ctx, opts)
	refreshProfile()
	repair := time.NewTicker(SyncInterval)
	defer repair.Stop()
	if err := s.syncContainersToStore(ctx, st); err != nil {
		return err
	}
	var pending <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			return fmt.Errorf("Docker event stream ended: %w", err)
		case e := <-changes:
			switch e.Action {
			case events.ActionCreate, events.ActionStart, events.ActionStop, events.ActionPause, events.ActionUnPause,
				events.ActionKill, events.ActionDie, events.ActionOOM, events.ActionDestroy,
				events.ActionHealthStatusRunning, events.ActionHealthStatusHealthy, events.ActionHealthStatusUnhealthy:
				if pending == nil {
					pending = time.After(EventsDebounceInterval)
				}
			}
			continue
		case <-pending:
		case <-s.ContainersChanged():
		case <-repair.C:
			refreshProfile()
		}
		if err := s.syncContainersToStore(ctx, st); err != nil {
			return err
		}
		pending = nil
	}
}

func (s *Service) syncContainersToStore(ctx context.Context, st *store.Store) error {
	// List containers for all services, including stopped ones and deployment hooks.
	result, err := s.ListServiceContainers(ctx)
	if err != nil {
		return fmt.Errorf("list service containers: %w", err)
	}

	return st.PublishContainers(ctx, result)
}
