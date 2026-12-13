package client

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/docker/docker/api/types/volume"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/operation"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type volumeOwner struct {
	pb.UnimplementedDockerServer
	created chan string
	removed chan string
}

func (o volumeOwner) CreateVolume(_ context.Context, req *pb.CreateVolumeRequest) (*pb.CreateVolumeResponse, error) {
	var opts volume.CreateOptions
	if err := json.Unmarshal(req.Options, &opts); err != nil {
		return nil, err
	}
	o.created <- opts.Name
	return &pb.CreateVolumeResponse{Volume: req.Options}, nil
}

func (volumeOwner) ListVolumes(context.Context, *pb.ListVolumesRequest) (*pb.ListVolumesResponse, error) {
	return &pb.ListVolumesResponse{Response: []byte(`{"Volumes":[{"Name":"data"}]}`)}, nil
}

func (o volumeOwner) RemoveVolume(_ context.Context, req *pb.RemoveVolumeRequest) (*emptypb.Empty, error) {
	if !req.Force {
		return nil, status.Error(codes.InvalidArgument, "expected force")
	}
	o.removed <- req.Id
	return &emptypb.Empty{}, nil
}

func TestPlannedVolumeAfterEntryLoss(t *testing.T) {
	owner := volumeOwner{created: make(chan string, 1), removed: make(chan string, 1)}
	a := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, directory{}) })
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterDockerServer(s, owner) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	volumes, err := cli.ListVolumes(t.Context(), &api.VolumeFilter{Machines: []string{"beta"}})
	require.NoError(t, err)
	require.Len(t, volumes, 1)
	require.Equal(t, "beta", volumes[0].MachineName)
	require.NoError(t, a.Close())
	op := operation.CreateVolumeOperation{
		VolumeSpec:  api.VolumeSpec{Type: api.VolumeTypeVolume, Name: "data"},
		MachineID:   "b",
		MachineName: "beta",
	}
	require.NoError(t, op.Execute(t.Context(), cli))
	require.Len(t, owner.created, 1)
	require.Equal(t, "data", <-owner.created)
	require.NoError(t, cli.RemoveMachineVolume(t.Context(), volumes[0], true))
	require.Len(t, owner.removed, 1)
	require.Equal(t, "data", <-owner.removed)
}
