package client

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/api/pb"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type ingressCluster struct {
	pb.CaddyClient
	fault    string
	mu       sync.Mutex
	verified []string
}

func (c *ingressCluster) DrainBackend(ctx context.Context, req *pb.DrainBackendRequest, _ ...grpc.CallOption) (*pb.DrainBackendResponse, error) {
	id := ctx.Value(destination{}).(string)
	if req.OldId != "blue" || req.ReplacementId != "green" || req.ReplacementMachine != "app" {
		return nil, fmt.Errorf("wrong target %s for %v", id, req)
	}
	if id == "west" && c.fault == "vanished" {
		return &pb.DrainBackendResponse{Outcome: pb.DrainBackendResponse_NO_PROXY}, nil
	}
	if id == "west" && c.fault == "missing" {
		return &pb.DrainBackendResponse{}, nil
	}
	if id == "west" && (c.fault == "lost reply" || c.fault == "offline") {
		return nil, fmt.Errorf("lost reply")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verified = append(c.verified, id)
	return &pb.DrainBackendResponse{Outcome: pb.DrainBackendResponse_CONFIRMED}, nil
}

func TestDrainBackend(t *testing.T) {
	green := api.MachineServiceContainer{MachineID: "app"}
	green.Container.InspectResponse = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "green"},
		Config:            &container.Config{Labels: map[string]string{api.LabelServiceID: "web"}},
		NetworkSettings:   &container.NetworkSettings{},
	}
	for _, fault := range []string{"vanished", "offline", "missing", "lost reply", "absent", ""} {
		t.Run(fault, func(t *testing.T) {
			c := &ingressCluster{fault: fault}
			cli := Client{Caddy: &CaddyClient{grpc: c}}
			proxies := []string{"east", "west"}
			if fault == "absent" {
				proxies = nil
			}
			err := cli.DrainBackend(t.Context(), "blue", green, proxies)
			if fault == "absent" {
				require.ErrorContains(t, err, "no running Caddy")
				return
			}
			if fault != "" {
				require.ErrorContains(t, err, "west")
				return
			}
			require.NoError(t, err)
			slices.Sort(c.verified)
			require.Equal(t, []string{"east", "west"}, c.verified)
		})
	}
}
