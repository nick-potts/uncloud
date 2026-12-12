package client

import (
	"context"
	"net"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func testConnection(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	register(server)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

type directory struct {
	pb.UnimplementedObservationsServer
}

func (directory) ListMachines(context.Context, *emptypb.Empty) (*pb.ListMachinesResponse, error) {
	return &pb.ListMachinesResponse{Machines: []*pb.MachineMember{
		{Machine: &pb.MachineInfo{Id: "a", Name: "alpha"}, State: pb.MachineMember_UP},
		{Machine: &pb.MachineInfo{Id: "b", Name: "beta"}},
	}}, nil
}

type worker struct {
	pb.UnimplementedObservationsServer
}

func (worker) InspectMachine(ctx context.Context, _ *emptypb.Empty) (*pb.InspectMachineResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if len(md.Get("machine")) != 0 || len(md.Get("machines")) != 0 || len(md.Get("other")) != 1 {
		return nil, status.Error(codes.InvalidArgument, "unexpected request metadata")
	}
	return &pb.InspectMachineResponse{Machine: &pb.MachineInfo{Id: "b"}}, nil
}

func TestDirectSelection(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, directory{}) })
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, worker{}) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	ctx := metadata.AppendToOutgoingContext(t.Context(), "other", "kept")
	resp, err := cli.InspectMachines(ctx, []string{"alpha", "b", "beta"})
	require.NoError(t, err)
	require.Len(t, resp, 2)
	require.Equal(t, codes.Unimplemented, status.Code(resp[0].Err))
	require.Equal(t, "a", resp[0].Machine.Id)
	require.NoError(t, resp[1].Err)
	require.Equal(t, "beta", resp[1].Machine.Name)
	require.Equal(t, "b", resp[1].Value.Machine.Id)
	_, err = cli.ObservationsClient.InspectMachine(MachineContext(ctx, "beta"), &emptypb.Empty{})
	require.NoError(t, err)
	_, err = cli.ObservationsClient.InspectMachine(MachineContext(ctx, "missing"), &emptypb.Empty{})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoError(t, a.Close())
	_, err = cli.ObservationsClient.InspectMachine(MachineContext(ctx, "b"), &emptypb.Empty{})
	require.NoError(t, err)
}

type inventory struct{ pb.UnimplementedDockerServer }

func (inventory) ListServiceContainers(context.Context, *pb.ListServiceContainersRequest) (*wrapperspb.BytesValue, error) {
	return wrapperspb.Bytes([]byte("[]")), nil
}

func TestUnknownPresenceDoesNotMeanServiceAbsent(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) {
		pb.RegisterObservationsServer(s, directory{})
		pb.RegisterDockerServer(s, inventory{})
	})
	b := testConnection(t, func(s *grpc.Server) {})
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	_, err := cli.InspectService(t.Context(), "web")
	require.ErrorContains(t, err, "beta")
}

func TestFanOutUsesIntroductionsAfterEntryLoss(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, directory{}) })
	b := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, worker{}) })
	cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
	ctx := metadata.AppendToOutgoingContext(t.Context(), "other", "kept")
	members, err := cli.ListMachines(ctx, nil)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.NoError(t, a.Close())

	// The entry failed after the command resolved its targets. Read each
	// invited owner, including the failed one. Never drop a missing result.
	resp, err := cli.InspectMachines(ctx, nil)
	require.NoError(t, err)
	require.Len(t, resp, 2)
	require.Error(t, resp[0].Err)
	require.NoError(t, resp[1].Err)
	require.Equal(t, "b", resp[1].Value.Machine.Id)
	resp, err = cli.InspectMachines(ctx, []string{"b"})
	require.NoError(t, err, "placement already supplied this ID")
	require.Len(t, resp, 1)
	require.NoError(t, resp[0].Err)
	_, err = cli.InspectMachines(ctx, []string{"beta"})
	require.Error(t, err, "resolving an editable name needs a live directory")
	_, err = cli.ListMachines(ctx, nil)
	require.Error(t, err, "an explicit live membership request must stay live")
}

type missingInventory struct {
	pb.UnimplementedDockerServer
	data string
}

func (m missingInventory) ListServiceContainers(context.Context, *pb.ListServiceContainersRequest) (*wrapperspb.BytesValue, error) {
	return wrapperspb.Bytes([]byte(m.data)), nil
}

func TestEmptyInventoryAndMissingReplyAreDifferent(t *testing.T) {
	a := testConnection(t, func(s *grpc.Server) {
		pb.RegisterObservationsServer(s, directory{})
		pb.RegisterDockerServer(s, inventory{})
	})
	for name, data := range map[string]string{
		"missing": "", "null": "null", "truncated": `[{"Id":"id"}`, "incomplete": `[{}]`,
		"missing desired spec": `[{"Id":"id","Config":{},"State":{}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			b := testConnection(t, func(s *grpc.Server) { pb.RegisterDockerServer(s, missingInventory{data: data}) })
			cli := newClient(&connections{entry: a, peers: map[string]*grpc.ClientConn{"a": a, "b": b}})
			results, err := cli.ServiceContainers(t.Context(), "web")
			require.NoError(t, err)
			require.Len(t, results, 2)
			require.NoError(t, results[0].Err)
			require.Empty(t, results[0].Value)
			require.Equal(t, "b", results[1].Machine.Id)
			require.Equal(t, codes.DataLoss, status.Code(results[1].Err))
			_, err = cli.InspectServices(t.Context(), []string{"web", "api"})
			require.ErrorContains(t, err, "beta")
			require.Equal(t, codes.DataLoss, status.Code(err))
		})
	}
}
