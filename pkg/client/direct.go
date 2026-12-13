package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"sync"
	"sync/atomic"

	"github.com/containerd/errdefs"
	dockerclient "github.com/docker/docker/client"
	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	transport "github.com/psviderski/uncloud/client"
	"github.com/psviderski/uncloud/internal/grpcversion"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Visit owns one temporary Waypost endpoint and lazy connections to each invited machine.
func Visit(ctx context.Context, dir, entry string) (*Client, error) {
	if dir == "" || entry == "" {
		return nil, errors.New("set both UNCLOUD_WAYPOST_DIR and UNCLOUD_WAYPOST_ENTRY")
	}

	visit, err := waypost.Visit(ctx, dir, entry)
	if err != nil {
		return nil, fmt.Errorf("visit through %s: %w", entry, err)
	}

	conns := &connections{
		visit:   visit,
		entryID: entry,
		peers:   make(map[string]*machineConn),
	}
	for _, id := range visit.Names() {
		conn, err := newMachineConn(func(ctx context.Context) (net.Conn, error) {
			return visit.Dial(ctx, id)
		})
		if err != nil {
			conns.Close()
			return nil, err
		}
		conns.peers[id] = conn
	}

	conns.entry = conns.peers[entry]
	if conns.entry == nil {
		conns.Close()
		return nil, fmt.Errorf("entry %q is not an invited machine", entry)
	}

	cli := newClient(conns)
	cli.operatorDir = dir
	return cli, nil
}

// Assignments returns the signed allocations from the start of this visit.
// Local and SSH connections have no operator directory.
func (cli *Client) Assignments() map[string]string {
	if cli.conn.visit == nil {
		return nil
	}
	return cli.conn.visit.Assignments()
}

// Each machine needs its own HTTP connection pool. A pooled connection never calls the dialer again.
type machineConn struct {
	*grpc.ClientConn
	engine *dockerclient.Client
}

func newMachineConn(dial func(context.Context) (net.Conn, error), opts ...grpc.DialOption) (*machineConn, error) {
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }))
	conn, err := transport.NewConn("passthrough:///machine", opts...)
	if err != nil {
		return nil, fmt.Errorf("create Uncloud API client: %w", err)
	}

	engine, err := dockerclient.NewClientWithOpts(
		dockerclient.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }),
		dockerclient.WithHTTPHeaders(map[string]string{grpcversion.ProtocolKey: grpcversion.Protocol}),
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("create Docker client: %w", err)
	}
	return &machineConn{ClientConn: conn, engine: engine}, nil
}

func (c *machineConn) Close() error {
	return errors.Join(c.engine.Close(), c.ClientConn.Close())
}

func engineError(err error) error {
	if errdefs.IsNotFound(err) {
		return fmt.Errorf("%w: %w", api.ErrNotFound, err)
	}
	return err
}

type connections struct {
	entry   *machineConn
	entryID string
	peers   map[string]*machineConn
	visit   *waypost.Session
	// A deployment already listed the machines for placement. Keep its
	// labels for subsequent fan-out, never its liveness as evidence.
	introduction atomic.Pointer[pb.ListMachinesResponse]
}

func (c *connections) Close() error {
	if c.peers == nil {
		return c.entry.Close()
	}
	var err error
	for _, conn := range c.peers {
		err = errors.Join(err, conn.Close())
	}
	if c.visit != nil {
		err = errors.Join(err, c.visit.Close())
	}
	return err
}

type destination struct{}

// MachineContext selects a machine by name or ID without forwarding the request through the entry machine.
func MachineContext(ctx context.Context, nameOrID string) context.Context {
	return context.WithValue(ctx, destination{}, nameOrID)
}

func (c *connections) machine(ctx context.Context) (*machineConn, error) {
	target := ctx.Value(destination{})
	if target == nil {
		return c.entry, nil
	}
	nameOrID, ok := target.(string)
	if !ok || nameOrID == "" {
		return nil, status.Error(codes.InvalidArgument, "one machine required")
	}

	if c.peers == nil {
		local, err := pb.NewObservationsClient(c.entry).InspectMachine(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, err
		}
		if nameOrID == local.Machine.Id || nameOrID == local.Machine.Name {
			return c.entry, nil
		}
		return nil, status.Errorf(codes.Unavailable, "machine %q requires a Waypost connection", nameOrID)
	}

	if conn := c.peers[nameOrID]; conn != nil {
		return conn, nil
	}
	machines, err := c.resolve(ctx, []string{nameOrID})
	if err != nil {
		return nil, err
	}
	conn := c.peers[machines[0].Machine.Id]
	if conn == nil {
		return nil, status.Errorf(codes.NotFound, "machine %q is not invited", nameOrID)
	}
	return conn, nil
}

func (c *connections) resolve(ctx context.Context, namesOrIDs []string) (api.MachineMembersList, error) {
	list := c.introduction.Load()
	// IDs are stable for the visit. A human name can change during it.
	for _, nameOrID := range namesOrIDs {
		if c.peers[nameOrID] == nil {
			list = nil
			break
		}
	}
	if list == nil {
		var err error
		list, err = pb.NewObservationsClient(c.entry).ListMachines(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, err
		}
	}

	if len(namesOrIDs) == 0 {
		missing := maps.Clone(c.peers)
		for _, member := range list.Machines {
			delete(missing, member.Machine.Id)
		}
		for id := range missing {
			return nil, status.Errorf(codes.Unavailable, "missing machine profile for invited member %s", id)
		}
	}

	machines, err := selectMembers(list.Machines, namesOrIDs)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if len(machines) == 0 {
		return nil, status.Error(codes.NotFound, "no machines in cluster")
	}
	return machines, nil
}

func (c *connections) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	conn, err := c.machine(ctx)
	if err != nil {
		return nil, err
	}
	return conn.NewStream(ctx, desc, method, opts...)
}

func (c *connections) Invoke(ctx context.Context, method string, req, reply any, opts ...grpc.CallOption) error {
	conn, err := c.machine(ctx)
	if err != nil {
		return err
	}
	return conn.Invoke(ctx, method, req, reply, opts...)
}

// Each selected owner contributes one ordinary result, including on failure.
// Keep the directory order. The caller decides whether partial success is useful.
func onMachines[T any](
	ctx context.Context, cli *Client, namesOrIDs []string, call func(context.Context) (T, error),
) ([]api.Result[T], error) {
	machines, err := cli.conn.resolve(ctx, namesOrIDs)
	if err != nil {
		return nil, err
	}

	results := make([]api.Result[T], len(machines))
	var wg sync.WaitGroup
	for i, member := range machines {
		machine := member.Machine
		wg.Go(func() {
			value, err := call(MachineContext(ctx, machine.Id))
			results[i] = api.Result[T]{
				Machine: machine,
				Value:   value,
				Err:     err,
			}
		})
	}
	wg.Wait()
	return results, ctx.Err()
}
