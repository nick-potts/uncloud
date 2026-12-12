package client

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/client/compose"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type planningOwner struct {
	pb.UnimplementedDockerServer
	calls atomic.Int32
	reply string
}

func (o *planningOwner) ListServiceContainers(ctx context.Context, req *pb.ListServiceContainersRequest) (*wrapperspb.BytesValue, error) {
	o.calls.Add(1)
	if !slices.Equal(req.ServiceNames, []string{"api", "web", "worker", "caddy"}) {
		return nil, status.Error(codes.InvalidArgument, "unexpected services")
	}
	if o.reply == "" {
		return wrapperspb.Bytes([]byte("[]")), nil
	}
	return wrapperspb.Bytes([]byte(o.reply)), nil
}

func TestComposeOwnerReads(t *testing.T) {
	var alpha, beta planningOwner
	a := testConnection(t, func(s *grpc.Server) {
		pb.RegisterObservationsServer(s, directory{})
		pb.RegisterDockerServer(s, &alpha)
	})
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterDockerServer(s, &beta) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	project := &types.Project{Services: types.Services{}}
	for _, name := range []string{"web", "api", "worker"} {
		project.Services[name] = types.ServiceConfig{Name: name, Image: "busybox:1.37"}
	}
	depends := func(name, dep string) {
		spec := project.Services[name]
		spec.DependsOn = types.DependsOnConfig{dep: {Required: true}, "optional": {Required: false}}
		project.Services[name] = spec
	}
	depends("web", "api")
	depends("api", "worker")
	plan, err := compose.PlanProject(t.Context(), cli, project, deploy.Options{})
	require.NoError(t, err)
	require.Len(t, plan.Services, 3)
	require.Equal(t, "worker", plan.Services[0].ServiceName)
	require.Equal(t, "api", plan.Services[1].ServiceName)
	require.Equal(t, "web", plan.Services[2].ServiceName)
	t.Logf("three services, owner calls alpha=%d beta=%d", alpha.calls.Load(), beta.calls.Load())
	require.EqualValues(t, 1, alpha.calls.Load())
	require.EqualValues(t, 1, beta.calls.Load())

	require.NoError(t, b.Close())
	_, err = compose.PlanProject(t.Context(), cli, project, deploy.Options{})
	require.ErrorContains(t, err, "beta")

	// A malformed project should fail before talking to the unavailable owner.
	depends("worker", "web")
	_, err = compose.PlanProject(t.Context(), cli, project, deploy.Options{})
	require.ErrorContains(t, err, "cycle")
}

func TestInspectServicesRejectsPartialInventory(t *testing.T) {
	alpha := &planningOwner{}
	alpha.reply = `[{"Id":"id","State":{},"Config":{"Labels":{"uncloud.service.name":"web","uncloud.service.id":"one"}},"ServiceSpec":{"name":"web"}}]`
	a := testConnection(t, func(s *grpc.Server) {
		pb.RegisterObservationsServer(s, directory{})
		pb.RegisterDockerServer(s, alpha)
	})
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterDockerServer(s, &pb.UnimplementedDockerServer{}) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	services, err := cli.InspectServices(t.Context(), []string{"api", "web", "worker", "caddy"})
	require.ErrorContains(t, err, "beta")
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Nil(t, services)
}
