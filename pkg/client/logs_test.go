package client

import (
	"context"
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
