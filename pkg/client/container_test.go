package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v2/pkg/progress"
	dockerclient "github.com/docker/docker/client"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/docker"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

type ownerDocker struct{ pb.DockerClient }

func (ownerDocker) WaitHealthy(ctx context.Context, req *pb.HealthRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	if targets := ctx.Value(destination{}); targets != "worker" || req.Id != "new" {
		return nil, fmt.Errorf("wrong target %v for %s", targets, req.Id)
	}
	return &emptypb.Empty{}, nil
}

func TestHealthBeforeClusterDiscovery(t *testing.T) {
	cli := Client{Docker: &docker.Client{GRPCClient: ownerDocker{}}}
	owner := cli.OnMachine("worker", "worker", "web")
	require.NoError(t, owner.WaitContainerHealthy(t.Context(), "new", api.WaitContainerHealthyOptions{MonitorPeriod: new(time.Duration)}))
}

type pullProgress struct {
	progress.Writer
	events []progress.Event
}

func (p *pullProgress) Event(e progress.Event) { p.events = append(p.events, e) }

func TestPullImageWithProgress(t *testing.T) {
	const layer = `{"id":"layer","status":"Downloading","progressDetail":{"current":3,"total":4}}`
	for _, tc := range []struct{ name, tail, failure string }{
		{"complete", `{"status":"Downloaded newer image"}`, ""},
		{"registry error", `{"errorDetail":{"message":"denied"}}`, "denied"},
		{"truncated stream", `{"status":`, "decode image pull message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := make(chan struct{})
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(closed)
				if r.URL.Query().Get("fromImage") != "localhost:5000/app" {
					http.Error(w, "unexpected image", http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, layer, tc.tail)
				if tc.name == "registry error" {
					// Docker can report an error before closing the response.
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}
			}))
			defer engine.Close()
			apiClient, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://" + strings.TrimPrefix(engine.URL, "http://")))
			require.NoError(t, err)
			defer apiClient.Close()
			service := docker.NewService(apiClient, t.TempDir())
			conn := testConnection(t, func(server *grpc.Server) {
				pb.RegisterDockerServer(server, docker.NewServer(service, nil, nil, docker.ServerOptions{}))
			})
			cli := Client{Docker: docker.NewClient(conn)}
			pw := &pullProgress{}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = progress.WithContextWriter(ctx, pw)
			err = cli.pullImageWithProgress(ctx, "localhost:5000/app:latest", "worker", "container")

			select {
			case <-closed:
			case <-ctx.Done():
				t.Fatal("pull did not close the Docker response")
			}
			require.Len(t, pw.events, 3)
			start, download, end := pw.events[0], pw.events[1], pw.events[2]
			require.Equal(t, "Pulling", start.StatusText)
			require.Equal(t, "container", start.ParentID)
			require.Equal(t, start.ID, download.ParentID)
			require.Equal(t, "layer on worker", download.ID)
			require.Equal(t, 75, download.Percent)
			require.Equal(t, start.ID, end.ID)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				require.Equal(t, progress.Error, end.Status)
				require.Contains(t, end.StatusText, tc.failure)
				return
			}
			require.NoError(t, err)
			require.Equal(t, progress.Done, end.Status)
			require.Equal(t, "Pulled", end.StatusText)
		})
	}
}
