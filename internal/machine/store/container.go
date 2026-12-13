package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/psviderski/uncloud/pkg/api"
)

const containers = "containers"

// PublishContainers replaces only this machine's inventory. An empty inventory
// withdraws all of its containers. Failed Docker reads must never call this.
func (s *Store) PublishContainers(ctx context.Context, local []api.ServiceContainer) error {
	inventory := make([]api.Replica, len(local))
	for i, ctr := range local {
		if ctr.ContainerJSONBase == nil || ctr.Config == nil {
			return errors.New("incomplete Docker inspection")
		}
		inventory[i] = ctr.Replica()
	}
	slices.SortFunc(inventory, func(a, b api.Replica) int { return cmp.Compare(a.ID, b.ID) })
	data, err := json.Marshal(inventory)
	if err != nil {
		return err
	}
	return s.publish(ctx, &s.inventories, containers, data)
}

// Containers returns a read-only view shared by DNS and Caddy until
// the next publication. Each record contains values and the authenticated owner.
func (s *Store) Containers() ([]api.Replica, <-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.inventories.changed
	if s.invalidated == changed {
		return s.inventory, changed, nil
	}
	var records []api.Replica
	for _, id := range slices.Sorted(maps.Keys(s.assigned)) {
		data := s.inventories.values[id]
		if data == nil {
			continue
		}
		var local []api.Replica
		if err := json.Unmarshal(data, &local); err != nil {
			return nil, nil, err
		}
		for _, ctr := range local {
			ctr.MachineID = id
			records = append(records, ctr)
		}
	}
	s.inventory, s.invalidated = records, changed
	return records, changed, nil
}
