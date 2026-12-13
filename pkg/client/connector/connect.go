package connector

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/psviderski/uncloud/pkg/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
)

// TCP opens the direct bootstrap API exposed by ucind.
func TCP(addr netip.AddrPort) (*client.Client, error) {
	// Limit reconnect delay for local Docker hosts.
	backoffConfig := backoff.DefaultConfig
	backoffConfig.MaxDelay = 5 * time.Second
	return client.New(func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", addr.String())
	}, grpc.WithConnectParams(grpc.ConnectParams{
		Backoff:           backoffConfig,
		MinConnectTimeout: 5 * time.Second,
	}))
}

// Unix opens the local daemon API.
func Unix(socketPath string) (*client.Client, error) {
	return client.New(func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socketPath)
	})
}
