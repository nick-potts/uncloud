package connector

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestUnixConnectorReconnectsAfterSocketReplacement(t *testing.T) {
	// Use a custom pattern instead of t.TempDir() to create a short path for the socket on macOS
	// because it has a 104 character limit.
	t.TempDir()
	dir, err := os.MkdirTemp("", "uncloud-")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.RemoveAll(dir))
	})
	socketPath := filepath.Join(dir, "uncloud.sock")
	conn, err := Unix(socketPath)
	require.NoError(t, err, "creating a gRPC channel must not require the socket to exist")
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})

	client := conn.ObservationsClient
	first := startHealthServer(t, socketPath)
	requireHealthCheck(t, client)

	first.Stop()

	second := startHealthServer(t, socketPath)
	t.Cleanup(second.Stop)
	requireHealthCheck(t, client)
}

type localMachine struct {
	pb.UnimplementedObservationsServer
}

func (localMachine) InspectMachine(context.Context, *emptypb.Empty) (*pb.InspectMachineResponse, error) {
	return &pb.InspectMachineResponse{Machine: &pb.MachineInfo{Id: "local"}}, nil
}

func startHealthServer(t *testing.T, socketPath string) *grpc.Server {
	t.Helper()

	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	server := grpc.NewServer()
	pb.RegisterObservationsServer(server, localMachine{})

	go func() {
		_ = server.Serve(listener)
	}()

	return server
}

func requireHealthCheck(t *testing.T, client pb.ObservationsClient) {
	t.Helper()

	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		resp, err := client.InspectMachine(ctx, &emptypb.Empty{})
		return err == nil && resp.Machine.Id == "local"
	}, 15*time.Second, 100*time.Millisecond)
}
