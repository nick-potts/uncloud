package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/testwaypost"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type logStream struct {
	grpc.ServerStream
	ctx  context.Context
	send func(*pb.LogEntry) error
}

func (s logStream) Context() context.Context      { return s.ctx }
func (s logStream) Send(entry *pb.LogEntry) error { return s.send(entry) }

func TestContainerLogs(t *testing.T) {
	t.Parallel()

	const (
		containerID = "container-id"
		firstLog    = "2025-01-01T00:00:00.000000000Z first message\n"
		secondLog   = "2025-01-01T00:00:01.000000000Z second message\n"
	)

	var multiplexedLogs bytes.Buffer
	_, err := stdcopy.NewStdWriter(&multiplexedLogs, stdcopy.Stdout).Write([]byte(firstLog))
	require.NoError(t, err)
	_, err = stdcopy.NewStdWriter(&multiplexedLogs, stdcopy.Stderr).Write([]byte(secondLog))
	require.NoError(t, err)

	tests := []struct {
		name     string
		tty      bool
		logs     []byte
		streams  []pb.LogEntry_StreamType
		messages []string
	}{
		{
			name:     "TTY raw stream",
			tty:      true,
			logs:     []byte(firstLog + strings.TrimSuffix(secondLog, "\n")),
			streams:  []pb.LogEntry_StreamType{pb.LogEntry_STDOUT, pb.LogEntry_STDOUT},
			messages: []string{"first message\n", "second message"},
		},
		{
			name:     "non-TTY multiplexed stream",
			logs:     multiplexedLogs.Bytes(),
			streams:  []pb.LogEntry_StreamType{pb.LogEntry_STDOUT, pb.LogEntry_STDERR},
			messages: []string{"first message\n", "second message\n"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine := NewMockAPIClient(t)
			engine.EXPECT().ContainerInspect(mock.Anything, containerID).Return(container.InspectResponse{
				Config: &container.Config{Tty: tt.tty},
			}, nil)
			engine.EXPECT().ContainerLogs(mock.Anything, containerID, container.LogsOptions{
				ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: "-1", Since: "1h", Until: "1m",
			}).Return(io.NopCloser(bytes.NewReader(tt.logs)), nil)
			server := NewServer(NewService(engine, t.TempDir()), nil, nil, ServerOptions{})
			var entries []*pb.LogEntry
			stream := logStream{ctx: t.Context(), send: func(entry *pb.LogEntry) error {
				entries = append(entries, entry)
				return nil
			}}
			req := &pb.LogsRequest{Id: containerID, Tail: -1, Since: "1h", Until: "1m"}
			require.NoError(t, server.ContainerLogs(req, stream))
			require.Len(t, entries, len(tt.messages))
			for i := range entries {
				assert.Equal(t, tt.streams[i], entries[i].Stream)
				assert.Equal(t, tt.messages[i], string(entries[i].Message))
				assert.Equal(t, time.Date(2025, 1, 1, 0, 0, i, 0, time.UTC), entries[i].Timestamp.AsTime())
			}
		})
	}
}

func TestFollowIdleContainerLogs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	engine := NewMockAPIClient(t)
	engine.EXPECT().ContainerInspect(mock.Anything, "idle").Return(container.InspectResponse{}, nil)
	engine.EXPECT().ContainerLogs(mock.Anything, "idle", container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: true, Tail: "3",
	}).Return(reader, nil)
	server := NewServer(NewService(engine, t.TempDir()), nil, nil, ServerOptions{})
	started := time.Now()
	var heartbeats int
	stream := logStream{ctx: ctx, send: func(entry *pb.LogEntry) error {
		assert.Equal(t, pb.LogEntry_HEARTBEAT, entry.Stream)
		assert.False(t, entry.Timestamp.AsTime().Before(started))
		assert.True(t, entry.Timestamp.AsTime().Before(time.Now()))
		heartbeats++
		if heartbeats == 2 {
			cancel()
		}
		return nil
	}}
	err := server.ContainerLogs(&pb.LogsRequest{Id: "idle", Follow: true, Tail: 3}, stream)
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Equal(t, 2, heartbeats)
}

func TestFailedInspectionKeepsLastInventory(t *testing.T) {
	ctx := t.Context()
	st := testwaypost.View(t, map[string][]api.Replica{"a": {{ID: "web"}}})
	engine := NewMockAPIClient(t)
	engine.EXPECT().Events(mock.Anything, mock.Anything).Return(nil, nil)
	engine.EXPECT().ContainerList(mock.Anything, mock.Anything).Return([]container.Summary{{ID: "web"}}, nil)
	engine.EXPECT().ContainerInspect(mock.Anything, "web").Return(container.InspectResponse{}, io.ErrUnexpectedEOF)
	service := NewService(engine, t.TempDir())
	require.ErrorIs(t, service.WatchAndSyncContainers(ctx, st, func() {}), io.ErrUnexpectedEOF)
	view, _, err := st.Containers()
	require.NoError(t, err)
	require.Len(t, view, 1)
	require.Equal(t, "web", view[0].ID)
}

func TestInspectServicesFiltersBeforeInspect(t *testing.T) {
	ctx := t.Context()
	engine := NewMockAPIClient(t)
	engine.EXPECT().ContainerList(ctx, mock.MatchedBy(func(opts container.ListOptions) bool { return opts.All })).Return([]container.Summary{
		{ID: "unrelated", Labels: map[string]string{api.LabelServiceName: "private"}},
		{ID: "requested", Labels: map[string]string{api.LabelServiceName: "worker"}},
	}, nil).Once()
	engine.EXPECT().ContainerInspect(ctx, "requested").Return(container.InspectResponse{}, io.ErrUnexpectedEOF).Once()
	server := Server{service: NewService(engine, t.TempDir())}
	_, err := server.ListServiceContainers(ctx, &pb.ListServiceContainersRequest{ServiceNames: []string{"web", "worker"}})
	require.ErrorContains(t, err, "inspect service container requested")
}

func TestListRPCsPreserveDockerFilters(t *testing.T) {
	ctx := t.Context()
	engine := NewMockAPIClient(t)
	server := NewServer(NewService(engine, t.TempDir()), nil, nil, ServerOptions{})
	label := filters.Arg("label", "app=web")
	options, err := json.Marshal(container.ListOptions{Filters: filters.NewArgs(label)})
	require.NoError(t, err)

	engine.EXPECT().ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", api.LabelManaged), filters.Arg("label", api.LabelServiceID),
	)}).Return(nil, nil).Once()
	empty, err := server.ListServiceContainers(ctx, &pb.ListServiceContainersRequest{})
	require.NoError(t, err)
	require.JSONEq(t, "[]", string(empty.Value))

	engine.EXPECT().ImageList(ctx, image.ListOptions{Filters: filters.NewArgs(label), Manifests: true}).Return(nil, nil).Once()
	engine.EXPECT().Info(ctx).Return(system.Info{}, nil).Once()
	_, err = server.ListImages(ctx, &pb.ListImagesRequest{Options: options})
	require.NoError(t, err)

	engine.EXPECT().VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(label)}).Return(volume.ListResponse{}, nil).Once()
	_, err = server.ListVolumes(ctx, &pb.ListVolumesRequest{Options: options})
	require.NoError(t, err)
}

func TestContainerSpecSurvivesRestart(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	id := strings.Repeat("a", 64)
	engine := NewMockAPIClient(t)
	engine.EXPECT().ContainerInspect(ctx, "web").Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: id, Name: "/web"},
		Config:            &container.Config{Labels: map[string]string{api.LabelManaged: ""}},
	}, nil)
	s := NewService(engine, dir)
	_, err := s.InspectServiceContainer(ctx, "web")
	require.ErrorContains(t, err, "service spec not found")
	require.NoError(t, s.saveSpec(id, api.ServiceSpec{Name: "web"}))
	before, err := os.Open(s.specPath(id))
	require.NoError(t, err)
	defer before.Close()
	info, err := before.Stat()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	labels := map[string]string{"version": "two"}
	require.NoError(t, s.UpdateServiceContainer(ctx, "web", api.UpdateContainerOptions{ServiceLabels: &labels}))
	require.Empty(t, s.created, "a label change only updates the owner spec")
	// Readers that opened the previous spec must still see it in full.
	var old api.ServiceSpec
	require.NoError(t, json.NewDecoder(before).Decode(&old))
	require.Equal(t, "web", old.Name)
	require.Empty(t, old.Labels)

	s = NewService(engine, dir)
	ctr, err := s.InspectServiceContainer(ctx, "web")
	require.NoError(t, err)
	require.Equal(t, "web", ctr.Name)
	require.Equal(t, labels, ctr.ServiceSpec.Labels)
	engine.EXPECT().ContainerRemove(ctx, id, container.RemoveOptions{}).Return(nil)
	server := NewServer(s, nil, nil, ServerOptions{})
	_, err = server.RemoveServiceContainer(ctx, &pb.RemoveContainerRequest{Id: "web"})
	require.NoError(t, err)
	require.NoFileExists(t, s.specPath(id))
}

func TestCreateRollsBackWhenSpecCannotBeSaved(t *testing.T) {
	ctx := t.Context()
	engine := NewMockAPIClient(t)
	s := NewService(engine, t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(s.dataDir, "containers"), nil, 0o600))
	server := NewServer(s, func() netip.Addr { return netip.Addr{} }, nil, ServerOptions{})
	id := strings.Repeat("b", 64)
	engine.EXPECT().ContainerCreate(ctx, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "web-1234").
		Return(container.CreateResponse{ID: id}, nil)
	engine.EXPECT().ContainerRemove(ctx, id, container.RemoveOptions{RemoveVolumes: true}).Return(nil)
	_, err := server.CreateServiceContainer(ctx, &pb.CreateServiceContainerRequest{
		ServiceId: strings.Repeat("a", 32), ContainerName: "web-1234",
		ServiceSpec: []byte(`{"name":"web","container":{"image":"busybox:latest"}}`),
	})
	require.ErrorContains(t, err, "store service spec")
}

func TestUpdateCannotRestoreRemovedSpec(t *testing.T) {
	ctx := t.Context()
	id := strings.Repeat("c", 64)
	engine := NewMockAPIClient(t)
	s := NewService(engine, t.TempDir())
	server := NewServer(s, nil, nil, ServerOptions{})
	require.NoError(t, s.saveSpec(id, api.ServiceSpec{Name: "web"}))
	engine.EXPECT().ContainerInspect(ctx, id).Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: id},
		Config:            &container.Config{Labels: map[string]string{api.LabelManaged: ""}},
	}, nil)
	engine.EXPECT().ContainerRemove(ctx, id, container.RemoveOptions{}).Return(nil)
	engine.EXPECT().ContainerUpdate(ctx, id, mock.Anything).Run(func(context.Context, string, container.UpdateConfig) {
		_, err := server.RemoveServiceContainer(ctx, &pb.RemoveContainerRequest{Id: id})
		require.NoError(t, err)
	}).Return(container.UpdateResponse{}, nil)

	cpu := int64(api.Core)
	_, err := server.UpdateServiceContainer(ctx, &pb.UpdateServiceContainerRequest{Id: id, Cpu: &cpu})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoFileExists(t, s.specPath(id))
	require.Empty(t, s.created)
}
