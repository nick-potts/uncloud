package docker

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func proxyClient(t *testing.T, server pb.DockerServer) *Client {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	pb.RegisterDockerServer(grpcServer, server)
	go grpcServer.Serve(listener)
	t.Cleanup(grpcServer.Stop)
	cc, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { cc.Close() })
	return NewClient(cc)
}

func TestProxyServicePortRejectsInvalidTarget(t *testing.T) {
	c := proxyClient(t, &Server{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id := strings.Repeat("a", 64)
	for _, req := range []*pb.ServicePortFrame{
		{ContainerId: "web", Port: 80},
		{ContainerId: id[:12], Port: 80},
		{ContainerId: id, Port: 0},
		{ContainerId: id, Port: 65536},
		{ContainerId: id, Port: 80, Data: []byte("early")},
	} {
		stream, err := c.GRPCClient.ProxyServicePort(ctx)
		require.NoError(t, err)
		require.NoError(t, stream.Send(req))
		_, err = stream.Recv()
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

func TestProxyServicePortReportsOwnerError(t *testing.T) {
	c := proxyClient(t, &Server{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, conn := tcpPair(t)
	defer conn.Close()
	err := c.ProxyServicePort(ctx, "web", 80, conn)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

type portServer struct {
	pb.UnimplementedDockerServer
	conn *net.TCPConn
}

func (s portServer) ProxyServicePort(stream pb.Docker_ProxyServicePortServer) error {
	defer s.conn.Close()
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return copyServicePort(stream.Context(), stream, s.conn)
}

func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer l.Close()
	a, err := net.DialTCP("tcp4", nil, l.Addr().(*net.TCPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { a.Close() })
	b, err := l.AcceptTCP()
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	require.NoError(t, a.SetDeadline(time.Now().Add(5*time.Second)))
	return a, b
}

func TestProxyServicePort(t *testing.T) {
	for _, first := range []string{"client", "service", "cancel"} {
		t.Run(first, func(t *testing.T) {
			local, in := tcpPair(t)
			remote, out := tcpPair(t)
			c := proxyClient(t, portServer{conn: out})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer in.Close()
				done <- c.ProxyServicePort(ctx, strings.Repeat("a", 64), 80, in)
			}()
			if first == "cancel" {
				_, err := local.Write([]byte("x"))
				require.NoError(t, err)
				_, err = io.ReadFull(remote, make([]byte, 1))
				require.NoError(t, err)
				cancel()
				require.Error(t, <-done)
				_, err = remote.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
				return
			}
			if first == "service" {
				local, remote = remote, local
			}
			for _, data := range []string{strings.Repeat("hello", 20000), "reply"} {
				_, err := io.WriteString(local, data)
				require.NoError(t, err)
				require.NoError(t, local.CloseWrite())
				got, err := io.ReadAll(remote)
				require.NoError(t, err)
				require.Equal(t, data, string(got))
				local, remote = remote, local
			}
			require.NoError(t, <-done)
		})
	}
}
