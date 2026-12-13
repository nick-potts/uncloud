package connector

import (
	"fmt"
	"net/netip"
	"time"

	transport "github.com/psviderski/uncloud/client"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/psviderski/uncloud/pkg/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
)

// TCP opens the direct bootstrap API exposed by ucind.
func TCP(addr netip.AddrPort) (*client.Client, error) {
	// Limit reconnect delay for local Docker hosts.
	backoffConfig := backoff.DefaultConfig
	backoffConfig.MaxDelay = 5 * time.Second
	return dial(addr.String(), grpc.WithConnectParams(grpc.ConnectParams{
		Backoff:           backoffConfig,
		MinConnectTimeout: 5 * time.Second,
	}))
}

// Unix opens the local daemon API.
func Unix(socketPath string) (*client.Client, error) {
	return dial("unix:" + socketPath)
}

func dial(target string, opts ...grpc.DialOption) (*client.Client, error) {
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	conn, err := transport.NewConn(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("create Uncloud API client: %w", err)
	}
	return client.New(conn), nil
}
