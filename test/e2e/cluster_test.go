package e2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/grpcversion"
	"github.com/psviderski/uncloud/internal/ucind"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func createTestCluster(
	t *testing.T, name string, opts ucind.CreateClusterOptions,
) (ucind.Cluster, *ucind.Provisioner) {
	dockerCli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	require.NoError(t, err)

	p := ucind.NewProvisioner(dockerCli, filepath.Join(t.TempDir(), "config.yaml"))
	ctx := context.Background()

	// Use the existing cluster if specified by the environment variable.
	envName := os.Getenv("TEST_CLUSTER_NAME")
	if envName != "" {
		c, err := p.InspectCluster(ctx, envName)
		if err == nil {
			c.WaypostDir = os.Getenv("UNCLOUD_WAYPOST_DIR")
			requireMesh(t, c)
			return c, p
		}
		if !errors.Is(err, ucind.ErrNotFound) {
			require.NoError(t, err)
		}
	}

	// Remove the cluster if it already exists. It could be left from a previous interrupted test run.
	require.NoError(t, p.RemoveCluster(ctx, name))

	c, err := p.CreateCluster(ctx, name, opts)
	require.NoError(t, err)
	assert.Equal(t, name, c.Name)
	assert.Len(t, c.Machines, opts.Machines)
	for _, m := range c.Machines {
		assert.NotEmpty(t, m.ID)
	}

	t.Cleanup(func() {
		require.NoError(t, p.RemoveCluster(ctx, name))
	})

	requireMesh(t, c)
	return c, p
}

// The tests require an all-to-all mesh. Ordinary enrollment only waits
// for the machine it just installed to serve the API.
func requireMesh(t *testing.T, c ucind.Cluster) {
	t.Helper()
	cli, err := client.Visit(t.Context(), c.WaypostDir, c.Machines[0].ID)
	require.NoError(t, err)
	defer cli.Close()
	for _, source := range c.Machines {
		ctx, cancel := context.WithTimeout(client.MachineContext(t.Context(), source.ID), 90*time.Second)
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			members, err := cli.ListMachines(ctx, nil)
			require.NoError(check, err)
			require.Len(check, members, len(c.Machines))
			details, err := cli.ObservationsClient.InspectMachine(ctx, &emptypb.Empty{})
			require.NoError(check, err)
			require.Equal(check, source.ID, details.GetMachine().GetId())
			for _, target := range c.Machines {
				member := members.FindByNameOrID(target.ID)
				require.NotNil(check, member)
				assert.Equal(check, pb.MachineMember_UP, member.State)
				if source.ID != target.ID {
					assert.NotNil(check, details.Rtts[target.ID], "%s to %s", source.Name, target.Name)
				}
			}
		}, 90*time.Second, 100*time.Millisecond, "waiting for all members on %s", source.Name)
		cancel()
	}
}

func visitCluster(t *testing.T, c ucind.Cluster) *client.Client {
	t.Helper()
	cli, err := client.Visit(context.Background(), c.WaypostDir, c.Machines[0].ID)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cli.Close()) })
	return cli
}

func TestClusterLifecycle(t *testing.T) {
	t.Parallel()

	name := "ucind-test.cluster-lifecycle"
	ctx := context.Background()
	c, p := createTestCluster(t, name, ucind.CreateClusterOptions{Machines: 3})

	t.Run("inspect", func(t *testing.T) {
		cluster, err := p.InspectCluster(ctx, name)
		require.NoError(t, err)

		assert.Equal(t, name, cluster.Name)
		assert.Len(t, cluster.Machines, 3)
		for _, m := range cluster.Machines {
			assert.NotEmpty(t, m.ID)
			assert.True(t, strings.HasPrefix(m.Name, "machine-"))
		}
	})

	t.Run("gRPC version check", func(t *testing.T) {
		cli := visitCluster(t, c)

		// A connection without protocol metadata acts like a client that predates version checks.
		oldConn, err := grpc.NewClient(
			c.Machines[0].APIAddress.String(), grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, oldConn.Close())
		})
		oldClient := pb.NewMachineClient(oldConn)

		assertVersionCheckFailed := func(t *testing.T, err error) {
			t.Helper()
			require.Error(t, err)
			st := status.Convert(err)
			assert.Equal(t, codes.FailedPrecondition, st.Code(), st.Message())
			assert.Contains(t, st.Message(), "expected Uncloud protocol")
		}

		t.Run("reject unary request from old client", func(t *testing.T) {
			_, err := pb.NewObservationsClient(oldConn).InspectMachine(ctx, &emptypb.Empty{})
			assertVersionCheckFailed(t, err)
		})

		t.Run("reject streaming request from old client", func(t *testing.T) {
			stream, err := oldClient.MachineLogs(ctx, &pb.LogsRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()
			assertVersionCheckFailed(t, err)
		})

		t.Run("reject incompatible protocol", func(t *testing.T) {
			reqCtx := metadata.AppendToOutgoingContext(ctx, "uncloud-protocol", "waypost-0")
			_, err := pb.NewObservationsClient(oldConn).InspectMachine(reqCtx, &emptypb.Empty{})
			assertVersionCheckFailed(t, err)
		})

		t.Run("accept direct request to another machine", func(t *testing.T) {
			reqCtx := client.MachineContext(ctx, c.Machines[1].ID)
			var header metadata.MD
			info, err := cli.ObservationsClient.InspectMachine(reqCtx, &emptypb.Empty{}, grpc.Header(&header))
			require.NoError(t, err)
			assert.Equal(t, c.Machines[1].ID, info.Machine.Id)
			assert.NotEmpty(t, header.Get(grpcversion.MetadataKeyServerVersion))
		})
	})

	t.Run("remove", func(t *testing.T) {
		err := p.RemoveCluster(ctx, name)
		require.NoError(t, err)

		_, err = p.InspectCluster(ctx, name)
		require.ErrorIs(t, err, ucind.ErrNotFound)
	})
}
