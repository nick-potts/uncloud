package grpcversion_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/psviderski/uncloud/client"
	"github.com/psviderski/uncloud/internal/grpcversion"
	"github.com/psviderski/uncloud/internal/version"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type service struct {
	*health.Server
	calls atomic.Int32
}

func (s *service) Check(ctx context.Context, req *pb.HealthCheckRequest) (*pb.HealthCheckResponse, error) {
	s.calls.Add(1)
	return s.Server.Check(ctx, req)
}

func (s *service) Watch(req *pb.HealthCheckRequest, stream pb.Health_WatchServer) error {
	s.calls.Add(1)
	return stream.Send(&pb.HealthCheckResponse{Status: pb.HealthCheckResponse_SERVING})
}

func TestProtocol(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.UnaryInterceptor(grpcversion.ServerUnaryInterceptor),
		grpc.StreamInterceptor(grpcversion.ServerStreamInterceptor))
	svc := &service{Server: health.NewServer()}
	pb.RegisterHealthServer(server, svc)
	go server.Serve(l)
	defer server.Stop()

	creds := grpc.WithTransportCredentials(insecure.NewCredentials())
	conn, err := client.NewConn(l.Addr().String(), creds)
	require.NoError(t, err)
	defer conn.Close()
	raw, err := grpc.NewClient(l.Addr().String(), creds)
	require.NoError(t, err)
	defer raw.Close()

	for _, tc := range []struct {
		name string
		conn *grpc.ClientConn
		md   metadata.MD
		want codes.Code
	}{
		{"matched", conn, nil, codes.OK},
		{"missing", raw, nil, codes.FailedPrecondition},
		{"legacy dev build", raw, metadata.Pairs("uncloud-client-version", "999.0.0-dev"), codes.FailedPrecondition},
		{"incompatible", raw, metadata.Pairs("uncloud-protocol", "waypost-0"), codes.FailedPrecondition},
		{"duplicate", conn, metadata.Pairs("uncloud-protocol", "waypost-0"), codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = metadata.NewOutgoingContext(ctx, tc.md)
			c := pb.NewHealthClient(tc.conn)
			before := svc.calls.Load()
			var header metadata.MD
			_, err := c.Check(ctx, &pb.HealthCheckRequest{}, grpc.Header(&header))
			require.Equal(t, tc.want, status.Code(err), "%v", err)
			stream, err := c.Watch(ctx, &pb.HealthCheckRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, tc.want, status.Code(err), "%v", err)
			if tc.want == codes.OK {
				require.Equal(t, before+2, svc.calls.Load())
				require.Equal(t, []string{version.String()}, header.Get(grpcversion.MetadataKeyServerVersion))
				header, err = stream.Header()
				require.NoError(t, err)
				require.Equal(t, []string{version.String()}, header.Get(grpcversion.MetadataKeyServerVersion))
			} else {
				require.Equal(t, before, svc.calls.Load())
			}
		})
	}
}
