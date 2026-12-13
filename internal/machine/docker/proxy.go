package docker

import (
	"context"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ProxyServicePort forwards one connection. The caller closes conn on return.
func (c *Client) ProxyServicePort(ctx context.Context, id string, port uint16, conn *net.TCPConn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.GRPCClient.ProxyServicePort(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&pb.ServicePortFrame{ContainerId: id, Port: uint32(port)}); err != nil {
		if err == io.EOF {
			_, err = stream.Recv()
		}
		return err
	}
	if err = copyServicePort(ctx, stream, conn); err != nil {
		return err
	}
	// Read the final RPC status after both TCP halves have closed.
	_, err = stream.Recv()
	if err == io.EOF {
		return nil
	}
	return err
}

func (s *Server) ProxyServicePort(stream pb.Docker_ProxyServicePortServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if !fullDockerIDRegex.MatchString(req.ContainerId) || req.Port == 0 || req.Port > 65535 || len(req.Data) != 0 {
		return status.Error(codes.InvalidArgument, "expected full container ID and TCP port")
	}
	ctr, err := s.service.InspectServiceContainer(stream.Context(), req.ContainerId)
	if err != nil {
		return dockerStatus(err)
	}
	if ctr.ID != req.ContainerId || !api.ValidateServiceID(ctr.ServiceID()) || ctr.IsHook() || !ctr.Healthy() {
		return status.Error(codes.FailedPrecondition, "expected a running healthy service container")
	}
	ip := ctr.UncloudNetworkIP()
	if !ip.IsPrivate() {
		return status.Error(codes.FailedPrecondition, "expected a private Uncloud network address")
	}
	addr := netip.AddrPortFrom(ip, uint16(req.Port))
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(stream.Context(), "tcp", addr.String())
	if err != nil {
		return status.Errorf(codes.Unavailable, "connect to service port %d: %v", req.Port, err)
	}
	defer conn.Close()
	return copyServicePort(stream.Context(), stream, conn.(*net.TCPConn))
}

type servicePortStream interface {
	Send(*pb.ServicePortFrame) error
	Recv() (*pb.ServicePortFrame, error)
}

func copyServicePort(ctx context.Context, stream servicePortStream, conn *net.TCPConn) error {
	done := make(chan error, 2)
	go func() {
		for {
			buf := make([]byte, 32*1024)
			n, err := conn.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&pb.ServicePortFrame{Data: buf[:n]}); sendErr != nil {
					done <- sendErr
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					err = stream.Send(&pb.ServicePortFrame{})
				}
				done <- err
				return
			}
		}
	}()
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				done <- err
				return
			}
			if frame.ContainerId != "" || frame.Port != 0 {
				done <- status.Error(codes.InvalidArgument, "unexpected service port header")
				return
			}
			if len(frame.Data) == 0 {
				done <- conn.CloseWrite()
				return
			}
			if _, err = conn.Write(frame.Data); err != nil {
				done <- err
				return
			}
		}
	}()
	for range 2 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			if err != nil {
				return err
			}
		}
	}
	return nil
}
