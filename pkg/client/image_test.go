package client

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/image"
	dockerclient "github.com/docker/docker/client"
	"github.com/opencontainers/go-digest"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/docker"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const cachedMachine = "good"

type imageLoader struct {
	dockerclient.APIClient
	archive, thin []byte
	machine       string
}

func (l imageLoader) ImageLoad(ctx context.Context, r io.Reader, _ ...dockerclient.ImageLoadOption) (image.LoadResponse, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return image.LoadResponse{}, err
	}
	target := l.machine
	expected := l.archive
	if target == cachedMachine {
		expected = l.thin
	}
	if !bytes.Equal(data, expected) {
		return image.LoadResponse{}, fmt.Errorf("wrong archive (%d bytes)", len(data))
	}
	reply := `{"stream":"Loaded image: app:latest"}`
	switch target {
	case cachedMachine:
	case "bad":
		reply = `{"stream":"Loading"}{"errorDetail":{"message":"disk full"}}`
	case "broken":
		reply = `{"stream":`
	default:
		return image.LoadResponse{}, fmt.Errorf("missing target")
	}
	return image.LoadResponse{JSON: true, Body: io.NopCloser(strings.NewReader(reply))}, nil
}

type imageProbe struct {
	pb.DockerServer
	cached, machine string
}

func (p imageProbe) PresentImageBlobs(ctx context.Context, req *pb.ImageBlobs) (*pb.ImageBlobs, error) {
	switch p.machine {
	case cachedMachine:
		if len(req.Digests) != 2 || req.Digests[0] != p.cached {
			return nil, status.Error(codes.InvalidArgument, "unexpected blob offer")
		}
		return &pb.ImageBlobs{Digests: []string{p.cached}}, nil
	case "broken":
		return nil, status.Error(codes.Unimplemented, "old daemon")
	default:
		return &pb.ImageBlobs{}, nil
	}
}

func TestPushImage(t *testing.T) {
	layer := bytes.Repeat([]byte("image"), 1<<20)
	cached := digest.FromBytes(layer)
	save := func(full bool) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		write := func(name string, data []byte) {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0o644}))
			_, err := tw.Write(data)
			require.NoError(t, err)
		}
		write("oci-layout", []byte("{}"))
		if full {
			write("blobs/sha256/"+cached.Encoded(), layer)
		}
		write("blobs/sha256/"+digest.FromString("new").Encoded(), []byte("new"))
		write("index.json", []byte("{}"))
		require.NoError(t, tw.Close())
		return buf.Bytes()
	}
	archive := save(true)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.48")
		case strings.HasSuffix(r.URL.Path, "/images/get") && r.URL.Query().Get("names") == "app:latest":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer local.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+local.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "1.48")
	conns := &connections{peers: map[string]*grpc.ClientConn{}}
	for _, id := range []string{cachedMachine, "bad", "broken"} {
		service := docker.NewService(imageLoader{archive: archive, thin: save(false), machine: id}, t.TempDir())
		conns.peers[id] = testConnection(t, func(server *grpc.Server) {
			pb.RegisterDockerServer(server, imageProbe{docker.NewServer(service, nil, nil, docker.ServerOptions{}), cached.String(), id})
		})
	}
	entry := testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, imageEntry{}) })
	connected := newClient(&connections{entry: entry, peers: conns.peers})
	require.NoError(t, connected.PushImage(t.Context(), "app", PushImageOptions{}))

	conns.entry = testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, imageCluster{}) })
	cli := newClient(conns)
	require.NoError(t, cli.PushImage(t.Context(), "app", PushImageOptions{Machines: []string{cachedMachine}}))
	err := cli.PushImage(t.Context(), "app:latest", PushImageOptions{AllMachines: true})
	require.ErrorContains(t, err, "disk full")
	require.ErrorContains(t, err, "decode Docker load response")
	require.NotContains(t, err.Error(), cachedMachine)
	_, err = cli.ListMachines(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, conns.entry.Close())
	require.NoError(t, cli.PushImage(t.Context(), "app", PushImageOptions{Machines: []string{cachedMachine}}))
}

type imageEntry struct {
	pb.UnimplementedObservationsServer
}

func (imageEntry) InspectMachine(context.Context, *emptypb.Empty) (*pb.InspectMachineResponse, error) {
	return &pb.InspectMachineResponse{Machine: &pb.MachineInfo{Id: cachedMachine, Name: "local"}}, nil
}

type imageCluster struct {
	pb.UnimplementedObservationsServer
}

func (imageCluster) ListMachines(context.Context, *emptypb.Empty) (*pb.ListMachinesResponse, error) {
	var resp pb.ListMachinesResponse
	for _, id := range []string{cachedMachine, "bad", "broken"} {
		resp.Machines = append(resp.Machines, &pb.MachineMember{Machine: &pb.MachineInfo{Id: id, Name: id}})
	}
	return &resp, nil
}
