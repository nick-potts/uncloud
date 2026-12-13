package client

import (
	"context"
	"fmt"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type liveLogs struct{ pb.UnimplementedMachineServer }

func (liveLogs) MachineLogs(req *pb.LogsRequest, stream grpc.ServerStreamingServer[pb.LogEntry]) error {
	if !req.Follow || req.Tail != 0 || req.Id != api.SystemServiceDocker {
		return status.Error(codes.InvalidArgument, "unexpected follow request")
	}
	entry := &pb.LogEntry{Stream: pb.LogEntry_STDERR, Timestamp: timestamppb.Now(), Message: []byte("ready")}
	if err := stream.Send(entry); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestMachineLogsFollowsHealthyOwnerAfterPeerError(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, directory{}) })
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterMachineServer(s, liveLogs{}) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	logs, err := cli.MachineLogs(ctx, api.SystemServiceDocker, api.ServiceLogsOptions{Follow: true})
	require.NoError(t, err)
	entries := collectEntries(t, logs, 2)
	require.Len(t, entries, 2)
	require.Equal(t, "alpha", entries[0].Metadata.MachineName)
	require.Equal(t, codes.Unimplemented, status.Code(entries[0].Err))
	require.Equal(t, "beta", entries[1].Metadata.MachineName)
	require.Equal(t, api.LogStreamStderr, entries[1].Stream)
	require.Equal(t, "ready", string(entries[1].Message))

	cancel()
	collectEntries(t, logs, 0)
}

type hookLogs struct{ missingInventory }

func (hookLogs) ContainerLogs(req *pb.LogsRequest, stream grpc.ServerStreamingServer[pb.LogEntry]) error {
	return stream.Send(&pb.LogEntry{Stream: pb.LogEntry_STDOUT, Timestamp: timestamppb.Now(), Message: []byte(req.Id)})
}

func TestServiceLogsAfterEntryLoss(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, directory{}) })
	b := testConnection(t, func(s *grpc.Server) {
		pb.RegisterDockerServer(s, hookLogs{missingInventory{data: `[{"Id":"hook","State":{},"Config":{"Labels":{
 "uncloud.service.name":"web","uncloud.service.id":"one","uncloud.service.hook":"pre-deploy"
 }},"ServiceSpec":{"name":"web"}}]`}})
	})
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	ctx := t.Context()
	_, _, err := cli.ServiceLogs(ctx, "web", api.ServiceLogsOptions{Machines: []string{"beta", "unknown"}})
	require.ErrorContains(t, err, "machines not found: unknown")
	_, _, err = cli.ServiceLogs(ctx, "web", api.ServiceLogsOptions{Machines: []string{"alpha"}})
	require.ErrorContains(t, err, "no service containers found")
	_, err = cli.ListMachines(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, a.Close())
	for _, machines := range [][]string{nil, {"beta"}, {"b"}} {
		t.Run(fmt.Sprint(machines), func(t *testing.T) {
			svc, logs, err := cli.ServiceLogs(ctx, "web", api.ServiceLogsOptions{Machines: machines, Containers: []string{"hook"}})
			require.NoError(t, err)
			require.Empty(t, svc.Containers)
			entries := collectEntries(t, logs, 0)
			require.Len(t, entries, 1)
			require.NoError(t, entries[0].Err)
			require.Equal(t, "hook", string(entries[0].Message))
			require.Equal(t, "beta", entries[0].Metadata.MachineName)
			require.Equal(t, "pre-deploy", entries[0].Metadata.Hook)
		})
	}
}
