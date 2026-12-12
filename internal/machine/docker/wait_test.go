package docker

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Supply a local image containing sh, sleep and test. No network or ports.
func TestDockerReceipts(t *testing.T) {
	image := os.Getenv("UNCLOUD_TEST_IMAGE")
	if image == "" {
		t.Skip("set UNCLOUD_TEST_IMAGE for live Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	engine, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	require.NoError(t, err)
	defer engine.Close()
	server := grpc.NewServer()
	pb.RegisterDockerServer(server, &Server{client: engine})
	l, err := net.Listen("unix", t.TempDir()+"/docker")
	require.NoError(t, err)
	go server.Serve(l)
	defer server.Stop()
	conn, err := grpc.NewClient("unix://"+l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	rpc := pb.NewDockerClient(conn)
	ctr, err := engine.ContainerCreate(ctx, &container.Config{
		Image:      image,
		Entrypoint: []string{"sh", "-c", "sleep 1; touch /ready; sleep 2; exit 23"},
		Healthcheck: &container.HealthConfig{
			Test:     []string{"CMD-SHELL", "test -e /ready"},
			Interval: 200 * time.Millisecond,
			Retries:  20,
		},
	}, &container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	require.NoError(t, err)
	defer engine.ContainerRemove(context.Background(), ctr.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	require.NoError(t, engine.ContainerStart(ctx, ctr.ID, container.StartOptions{}))
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	_, err = rpc.WaitHealthy(short, &pb.HealthRequest{Id: ctr.ID})
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	_, err = rpc.WaitHealthy(ctx, &pb.HealthRequest{Id: ctr.ID})
	require.NoError(t, err)
	exit, err := rpc.WaitForExit(ctx, wrapperspb.String(ctr.ID))
	require.NoError(t, err)
	require.EqualValues(t, 23, exit.Value)
	_, err = rpc.WaitHealthy(ctx, &pb.HealthRequest{Id: ctr.ID})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
