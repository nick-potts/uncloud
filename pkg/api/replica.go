package api

import (
	"net/netip"
	"time"

	"github.com/psviderski/uncloud/api/pb"
)

// Replica is all a peer needs for discovery, ingress and service listing.
// Its machine ID always comes from the authenticated publisher.
type Replica struct {
	MachineID   string `json:"-"`
	ID          string
	ServiceID   string
	ServiceName string
	Mode        string
	Image       string
	Created     time.Time
	IP          netip.Addr
	Ports       string `json:",omitempty"`
	Caddy       string `json:",omitempty"`
	Hook        bool   `json:",omitempty"`
	Healthy     bool

	// This describes the local Caddy layout. Only signed membership grants key access.
	ShareCertificates bool `json:",omitempty"`

	// An ingress can answer a challenge before it passes a health check.
	Running   bool   `json:",omitempty"`
	Accepting bool   `json:",omitempty"`
	StartedAt string `json:",omitempty"`
}

func (c *ServiceContainer) Replica() Replica {
	replica := Replica{
		ID:          c.ID,
		ServiceID:   c.ServiceID(),
		ServiceName: c.ServiceName(),
		Mode:        c.ServiceMode(),
		Image:       c.Config.Image,
		Created:     c.CreatedTime(),
		IP:          c.UncloudNetworkIP(),
		Ports:       c.Config.Labels[LabelServicePorts],
		Caddy:       c.ServiceSpec.CaddyConfig(),
		Hook:        c.IsHook(),
	}
	if c.State == nil {
		return replica
	}

	replica.Healthy = c.Healthy()
	if replica.ServiceName == CaddyServiceName {
		replica.ShareCertificates = c.ServiceSpec.SharesCaddyCertificates()
		replica.Running = c.State.Running
		replica.Accepting = c.State.Running && !c.State.Paused && !c.State.Restarting
		replica.StartedAt = c.State.StartedAt
	}
	return replica
}

// ServiceStatus contains the last reported replicas. InspectService reads complete specs from owners.
type ServiceStatus struct {
	ID         string
	Name       string
	Mode       string
	Containers []*pb.ReplicaStatus
}
