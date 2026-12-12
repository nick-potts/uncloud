package api

import (
	"net/netip"
	"time"

	"github.com/psviderski/uncloud/api/pb"
)

// Replica is all a peer needs for discovery, ingress and service listing.
// Its machine ID always comes from the authenticated publisher.
type Replica struct {
	MachineID                               string `json:"-"`
	ID, ServiceID, ServiceName, Mode, Image string
	Created                                 time.Time
	IP                                      netip.Addr
	Ports                                   string `json:",omitempty"`
	Caddy                                   string `json:",omitempty"`
	Hook                                    bool   `json:",omitempty"`
	Healthy                                 bool

	// An ingress can answer a challenge before it passes a health check.
	Running   bool   `json:",omitempty"`
	Accepting bool   `json:",omitempty"`
	StartedAt string `json:",omitempty"`
}

func (c *ServiceContainer) Replica() Replica {
	r := Replica{
		ID: c.ID, ServiceID: c.ServiceID(), ServiceName: c.ServiceName(), Mode: c.ServiceMode(),
		Image: c.Config.Image, Created: c.CreatedTime(), IP: c.UncloudNetworkIP(),
		Ports: c.Config.Labels[LabelServicePorts], Caddy: c.ServiceSpec.CaddyConfig(), Hook: c.IsHook(),
	}
	if c.State != nil {
		r.Healthy = c.Healthy()
		if r.ServiceName == CaddyServiceName {
			r.Running = c.State.Running
			r.Accepting = r.Running && !c.State.Paused && !c.State.Restarting
			r.StartedAt = c.State.StartedAt
		}
	}
	return r
}

// ServiceStatus contains the last reported replicas. InspectService reads complete specs from owners.
type ServiceStatus struct {
	ID, Name, Mode string
	Containers     []*pb.ReplicaStatus
}
