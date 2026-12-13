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
	"sync/atomic"
	"testing"

	dockerclient "github.com/docker/docker/client"
	"github.com/opencontainers/go-digest"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const cachedMachine = "good"

type imageProbe struct {
	pb.UnimplementedDockerServer
	cached, machine string
}

func (p imageProbe) PresentImageBlobs(ctx context.Context, req *pb.ImageBlobs) (*pb.ImageBlobs, error) {
	switch p.machine {
	case cachedMachine, "evicted":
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
	archive, thin := save(true), save(false)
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
	conns := &connections{peers: map[string]*machineConn{}}
	var evicted atomic.Bool
	for _, id := range []string{cachedMachine, "bad", "broken", "evicted"} {
		peer := testConnection(t, func(server *grpc.Server) {
			pb.RegisterDockerServer(server, imageProbe{cached: cached.String(), machine: id})
		})
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/v1.48/images/load" || r.URL.Query().Get("quiet") != "1" {
				http.NotFound(w, r)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if id == "evicted" && bytes.Equal(data, thin) {
				evicted.Store(true)
				fmt.Fprint(w, `{"stream":"Error unpacking image: missing blob"}`)
				return
			}
			expected := archive
			if id == cachedMachine {
				expected = thin
			}
			if !bytes.Equal(data, expected) {
				http.Error(w, "wrong archive", http.StatusBadRequest)
				return
			}
			switch id {
			case "bad":
				fmt.Fprint(w, `{"stream":"Loading"}{"errorDetail":{"message":"disk full"}}`)
			case "broken":
				fmt.Fprint(w, `{"stream":`)
			default:
				fmt.Fprint(w, `{"stream":"Loaded image: app:latest"}`)
			}
		}))
		t.Cleanup(remote.Close)
		engine, err := dockerclient.NewClientWithOpts(
			dockerclient.WithHost("tcp://"+remote.Listener.Addr().String()),
			dockerclient.WithVersion("1.48"),
		)
		require.NoError(t, err)
		peer.engine = engine
		conns.peers[id] = peer
	}
	conns.entry = testConnection(t, func(s *grpc.Server) { pb.RegisterObservationsServer(s, imageCluster{}) })
	cli := newClient(conns)
	require.NoError(t, cli.PushImage(t.Context(), "app", PushImageOptions{Machines: []string{cachedMachine}}))
	require.NoError(t, cli.PushImage(t.Context(), "app", PushImageOptions{Machines: []string{"evicted"}}))
	require.True(t, evicted.Load(), "the first load must omit the cached layer")
	err := cli.PushImage(t.Context(), "app:latest", PushImageOptions{AllMachines: true})
	require.ErrorContains(t, err, "disk full")
	require.ErrorContains(t, err, "decode Docker load response")
	require.NotContains(t, err.Error(), cachedMachine)
	_, err = cli.ListMachines(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, conns.entry.Close())
	require.NoError(t, cli.PushImage(t.Context(), "app", PushImageOptions{Machines: []string{cachedMachine}}))
}

type imageCluster struct {
	pb.UnimplementedObservationsServer
}

func (imageCluster) ListMachines(context.Context, *emptypb.Empty) (*pb.ListMachinesResponse, error) {
	var resp pb.ListMachinesResponse
	for _, id := range []string{cachedMachine, "bad", "broken", "evicted"} {
		resp.Machines = append(resp.Machines, &pb.MachineMember{Machine: &pb.MachineInfo{Id: id, Name: id}})
	}
	return &resp, nil
}
