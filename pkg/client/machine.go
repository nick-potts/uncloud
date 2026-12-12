package client

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (cli *Client) InspectMachine(ctx context.Context, nameOrID string) (*pb.MachineMember, error) {
	machines, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, err
	}
	if m := machines.FindByNameOrID(nameOrID); m != nil {
		return m, nil
	}
	return nil, api.ErrNotFound
}

// ListMachines asks the entry for current profiles, including offline members.
// Empty names select everyone. Names and IDs may refer to the same machine.
func (cli *Client) ListMachines(ctx context.Context, names []string) (api.MachineMembersList, error) {
	resp, err := cli.ObservationsClient.ListMachines(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	if cli.conn != nil && cli.conn.peers != nil {
		cli.conn.introduction.Store(proto.CloneOf(resp))
	}
	return selectMembers(resp.Machines, names)
}

func selectMembers(all api.MachineMembersList, names []string) (api.MachineMembersList, error) {
	if len(names) == 0 {
		return all, nil
	}
	var selected api.MachineMembersList
	var missing []string
	for _, name := range names {
		m := all.FindByNameOrID(name)
		if m == nil {
			missing = append(missing, name)
		} else if !slices.Contains(selected, m) {
			selected = append(selected, m)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("machines not found: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}

// ResetForEnrollment waits for the old daemon to stop accepting calls.
// Its reply can arrive before the connection closes.
func (cli *Client) ResetForEnrollment(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := cli.MachineClient.Reset(ctx, &pb.ResetRequest{}); err != nil {
		return err
	}
	cli.conn.entry.WaitForStateChange(ctx, connectivity.Ready)
	return ctx.Err()
}

// UpdateMachine updates the configuration of the machine identified by nameOrID.
func (cli *Client) UpdateMachine(
	ctx context.Context, nameOrID string, req *pb.UpdateMachineRequest,
) (*pb.MachineInfo, error) {
	ctx = MachineContext(ctx, nameOrID)
	resp, err := cli.MachineClient.UpdateMachine(ctx, req)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, fmt.Errorf("machine %w: %s", api.ErrNotFound, nameOrID)
		}
		return nil, err
	}
	return resp.Machine, nil
}

// RenameMachine renames an existing machine in the cluster.
func (cli *Client) RenameMachine(ctx context.Context, nameOrID, newName string) (*pb.MachineInfo, error) {
	req := &pb.UpdateMachineRequest{
		Name: &newName,
	}
	return cli.UpdateMachine(ctx, nameOrID, req)
}

// InspectMachines returns each selected owner's live details or its error.
func (cli *Client) InspectMachines(ctx context.Context, names []string) ([]api.Result[*pb.InspectMachineResponse], error) {
	return onMachines(ctx, cli, names, func(ctx context.Context) (*pb.InspectMachineResponse, error) {
		return cli.ObservationsClient.InspectMachine(ctx, &emptypb.Empty{})
	})
}
