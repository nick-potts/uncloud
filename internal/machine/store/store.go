// Package store projects Waypost's signed membership and machine observations
// into the current local view consumed by DNS, ingress and the CLI.
package store

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

const profile = "profile"

// The operator assigns network identities. Only the owner supplies runtime
// information. A disconnected machine retains its assignment and last observation.
type Store struct {
	node     *waypost.Node
	local    string
	revision uint64

	mu                    sync.Mutex
	assigned              map[string]*pb.MachineInfo
	profiles, inventories collection

	inventory   []api.Replica
	invalidated <-chan struct{}
}

type collection struct {
	values  map[string][]byte
	changed chan struct{}
}

func (c *collection) notify() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func New() *Store {
	return &Store{profiles: collection{make(map[string][]byte), make(chan struct{})},
		inventories: collection{make(map[string][]byte), make(chan struct{})}}
}

// Attach returns this machine's assignment from the verified invitation.
func (s *Store) Attach(ctx context.Context, node *waypost.Node) (*pb.MachineInfo, error) {
	owner, err := node.Identity(ctx)
	if err != nil {
		return nil, err
	}
	s.node, s.local = node, owner
	if err := s.directory(ctx); err != nil {
		return nil, err
	}
	return s.GetMachine(ctx, owner)
}

func (s *Store) directory(ctx context.Context) error {
	entries, rev, err := s.node.Assignments(ctx, s.revision)
	if err != nil {
		return err
	}
	assigned, err := DecodeAssignments(entries)
	if err != nil {
		return err
	}
	var saved map[string][]byte
	if s.revision == 0 {
		c, err := s.node.Snapshot(ctx, s.local, containers)
		if err != nil {
			return err
		}
		if c != nil {
			data, err := base64.StdEncoding.DecodeString(c.Value)
			if err != nil {
				return err
			}
			saved = map[string][]byte{s.local: data}
		}
	}
	s.revision = rev
	s.Restore(assigned, saved)
	return nil
}

// DecodeAssignments reads the same public records for a visiting CLI and a resident machine.
func DecodeAssignments(entries map[string]string) (map[string]*pb.MachineInfo, error) {
	assigned := make(map[string]*pb.MachineInfo, len(entries))
	for id, entry := range entries {
		data, err := base64.StdEncoding.DecodeString(entry)
		if err != nil {
			return nil, err
		}
		m := new(pb.MachineInfo)
		if err = proto.Unmarshal(data, m); err != nil {
			return nil, err
		}
		if m.Id != id || m.GetNetwork().GetSubnet() == nil || m.Network.ManagementIp == nil || m.Network.Validate() != nil {
			return nil, fmt.Errorf("invalid network assignment for %s", id)
		}
		assigned[id] = m
	}
	return assigned, nil
}

// Restore installs the verified directory. An optional initial inventory
// lets consumers keep the last good view until Docker answers again.
func (s *Store) Restore(assigned map[string]*pb.MachineInfo, saved map[string][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.assigned = assigned
	if saved != nil {
		s.inventories.values = saved
	}
	s.profiles.notify()
	s.inventories.notify()
}

// Follow reconnects through the resident endpoint. Changes can arrive before
// membership. Readers only see observations of currently assigned machines.
func (s *Store) Follow(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		for {
			if err := s.directory(ctx); err != nil {
				return err
			}
		}
	})
	for name, c := range map[string]*collection{profile: &s.profiles, containers: &s.inventories} {
		group.Go(func() error {
			known := map[string]uint64{}
			for {
				owners, updates, err := s.node.Changes(ctx, name, known)
				if err != nil {
					return err
				}
				next := make(map[string]uint64, len(owners))
				for _, id := range owners {
					next[id] = known[id]
					delete(known, id)
				}
				s.mu.Lock()
				for id := range known {
					delete(c.values, id)
				}
				for _, change := range updates {
					data, err := base64.StdEncoding.DecodeString(change.Value)
					if err != nil {
						s.mu.Unlock()
						return err
					}
					c.values[change.Owner] = data
					next[change.Owner] = change.Version
				}
				c.notify()
				s.mu.Unlock()
				known = next
			}
		})
	}
	if err := group.Wait(); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (s *Store) publish(ctx context.Context, c *collection, name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil || s.assigned[s.local] == nil {
		return errors.New("machine is not enrolled")
	}
	if bytes.Equal(c.values[s.local], data) {
		return nil
	}
	if _, err := s.node.Publish(ctx, name, base64.StdEncoding.EncodeToString(data)); err != nil {
		return err
	}
	c.values[s.local] = data
	c.notify()
	return nil
}

func (s *Store) PublishMachine(ctx context.Context, info *pb.MachineInfo) error {
	if info.GetId() != s.local {
		return errors.New("cannot publish another machine's profile")
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(info)
	if err != nil {
		return err
	}
	return s.publish(ctx, &s.profiles, profile, data)
}

func (s *Store) machine(id string) (*pb.MachineInfo, error) {
	assignment := s.assigned[id]
	if assignment == nil {
		return nil, fmt.Errorf("machine %q is not in the directory", id)
	}
	data := s.profiles.values[id]
	if data == nil {
		return proto.CloneOf(assignment), nil
	}
	m := new(pb.MachineInfo)
	if err := proto.Unmarshal(data, m); err != nil {
		return nil, err
	}
	// Subnets, management addresses and peer keys never come from the publisher.
	m.Id = id
	endpoints := m.GetNetwork().GetEndpoints()
	m.Network = proto.CloneOf(assignment.Network)
	if len(endpoints) > 0 {
		m.Network.Endpoints = endpoints
	}
	return m, nil
}

func (s *Store) Machines() ([]*pb.MachineInfo, <-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	machines := make([]*pb.MachineInfo, 0, len(s.assigned))
	for id := range s.assigned {
		m, err := s.machine(id)
		if err != nil {
			return nil, nil, err
		}
		machines = append(machines, m)
	}
	slices.SortFunc(machines, func(a, b *pb.MachineInfo) int { return cmp.Compare(a.Name, b.Name) })
	return machines, s.profiles.changed, nil
}

// Members adds a live presence hint for the caller. A path change cannot
// change either the directory or the facts consumed by DNS and ingress.
func (s *Store) Members(ctx context.Context) ([]*pb.MachineMember, error) {
	machines, _, err := s.Machines()
	if err != nil {
		return nil, err
	}
	peers, err := s.node.Peers(ctx, nil)
	if err != nil {
		return nil, err
	}
	online := map[string]bool{s.local: true}
	for _, id := range peers {
		online[id] = true
	}
	members := make([]*pb.MachineMember, len(machines))
	for i, info := range machines {
		members[i] = &pb.MachineMember{Machine: info}
		if online[info.Id] {
			members[i].State = pb.MachineMember_UP
		}
	}
	return members, nil
}

func (s *Store) GetMachine(ctx context.Context, id string) (*pb.MachineInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.machine(id)
}
