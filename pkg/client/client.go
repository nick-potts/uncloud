package client

import (
	"context"
	"os"

	"github.com/docker/cli/cli/streams"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/docker"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc"
)

// Client is a client for the machine API.
type Client struct {
	operatorDir string
	conn        *connections

	pb.MachineClient
	pb.ObservationsClient
	// Caddy provides Caddy configuration, deployment, and certificate inspection.
	Caddy *CaddyClient
	// Docker is a namespaced client for the Docker service to distinguish Uncloud-specific service container operations
	// from generic Docker operations.
	Docker *docker.Client
}

var _ api.Client = (*Client)(nil)

// New takes ownership of a connection to one machine.
// Use Visit to enter a network and address its other members directly.
func New(conn *grpc.ClientConn) *Client {
	return newClient(&connections{entry: conn})
}

func newClient(conn *connections) *Client {
	c := &Client{conn: conn}
	c.MachineClient = pb.NewMachineClient(c.conn)
	c.ObservationsClient = pb.NewObservationsClient(c.conn)
	c.Caddy = &CaddyClient{grpc: pb.NewCaddyClient(c.conn)}
	c.Docker = docker.NewClient(c.conn)

	return c
}

func (cli *Client) Close() error {
	return cli.conn.Close()
}

// progressOut returns an output stream for progress writer.
func (cli *Client) progressOut() *streams.Out {
	return streams.NewOut(os.Stdout)
}

func (cli *Client) MachineContext(ctx context.Context, nameOrID string) context.Context {
	return MachineContext(ctx, nameOrID)
}
