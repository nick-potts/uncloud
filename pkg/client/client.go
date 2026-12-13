package client

import (
	"context"
	"net"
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
	// Docker holds the Uncloud operations that run on the container owner.
	Docker *docker.Client
}

var _ api.Client = (*Client)(nil)

// New connects to one machine. Each dial opens a fresh stream to the same API socket.
// Use Visit to enter a network and address its other members directly.
func New(dial func(context.Context) (net.Conn, error), opts ...grpc.DialOption) (*Client, error) {
	conn, err := newMachineConn(dial, opts...)
	if err != nil {
		return nil, err
	}
	return newClient(&connections{entry: conn}), nil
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
