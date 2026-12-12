package cli

import (
	"context"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestRemoteMachineSSHAddresses(t *testing.T) {
	for _, prefix := range []string{"", "ssh://", "ssh+cli://", "ssh+go://"} {
		remote, err := ParseRemoteMachine(prefix+"admin@[2001:db8::1]:2200", "/keys/my key")
		require.NoError(t, err)
		require.Equal(t, "admin", remote.User)
		require.Equal(t, "2001:db8::1", remote.Host)
		require.Equal(t, 2200, remote.Port)
		saved := remote.connection("node1")
		require.Equal(t, "ssh://admin@[2001:db8::1]:2200", saved.String())
		require.Equal(t, "/keys/my key", saved.SSHKeyFile)
		require.Equal(t, "node1", saved.MachineID)
	}
}

type enrolledMachine struct {
	pb.MachineClient
}

func (enrolledMachine) PrepareMachine(context.Context, *pb.PrepareMachineRequest, ...grpc.CallOption) (*pb.MachineOffer, error) {
	return &pb.MachineOffer{Machine: &pb.MachineInfo{Id: "member", Name: "host1"}}, nil
}

func TestAddNeverResetsExistingMemberEvenWithYes(t *testing.T) {
	remote := &client.Client{MachineClient: enrolledMachine{}}
	members := map[string]*pb.MachineInfo{"member": {Id: "member"}}
	_, err := Enroll(t.Context(), "", remote, "host1", members, MachineOptions{AutoConfirm: true})
	require.ErrorContains(t, err, "already a member of this cluster")
}
