package caddyconfig

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/testwaypost"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
	"github.com/stretchr/testify/require"
)

const site = "web.example.com"

func runProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

type ingressFixture struct {
	*Controller
	cmd    *exec.Cmd
	record api.Replica
	url    string
}

func startIngress(t *testing.T) ingressFixture {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "admin.sock")
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	global := fmt.Sprintf("{\n admin unix/%s\n http_port %d\n default_bind 127.0.0.1\n auto_https off\n persist_config off\n}", socket, port)
	path := filepath.Join(dir, "Caddyfile")
	require.NoError(t, os.WriteFile(path, []byte(global+"\n"), 0o600))
	cmd := exec.Command("caddy", "run", "--config", path)
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	runProcess(t, cmd)
	c := testController(t, socket)
	c.caddyfilePath = path
	require.Eventually(t, c.client.IsAvailable, 5*time.Second, 10*time.Millisecond)
	return ingressFixture{c, cmd, newContainerRecordWithCaddyConfig("caddy", "127.0.0.1", global, c.machineID, time.Now()), fmt.Sprintf("http://127.0.0.1:%d/", port)}
}

func (f ingressFixture) check(t *testing.T, want string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", f.url, nil)
	require.NoError(t, err)
	req.Host = site
	req.Close = true
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

func backend(t *testing.T, id string) (*httptest.Server, api.MachineServiceContainer) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, id) }))
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	ctr := newContainer("127.0.0.1", fmt.Sprintf("%s:%d/http", site, port))
	ctr.ID = id
	ctr.Config.Labels[api.LabelServiceID] = "service"
	ctr.Config.Labels[api.LabelServiceName] = "web"
	return server, api.MachineServiceContainer{MachineID: "app", Container: ctr}
}

func observed(mc api.MachineServiceContainer) api.Replica {
	return newContainerRecord(mc.Container, mc.MachineID)
}

func TestDrainBackend(t *testing.T) {
	if _, err := exec.LookPath("caddy"); err != nil {
		t.Skip("requires caddy")
	}
	ctx := t.Context()
	old, blue := backend(t, "blue")
	greenServer, green := backend(t, "green")
	f := startIngress(t)
	records := []api.Replica{f.record, observed(blue), observed(green)}
	req := &pb.DrainBackendRequest{
		ServiceId: "service", OldId: "blue",
		ReplacementId: "green", ReplacementMachine: "app", ReplacementIp: "127.0.0.1",
		ReplacementPorts: green.Container.Config.Labels[api.LabelServicePorts],
	}
	require.NoError(t, f.generateAndLoadCaddyfile(ctx, records[:2]))
	f.check(t, "blue")
	require.ErrorIs(t, f.reconcile(ctx, records[:2], req), errMissingBackend)
	req.ReplacementIp = "127.0.0.2"
	require.ErrorContains(t, f.reconcile(ctx, records, req), "address differs")
	req.ReplacementIp = "127.0.0.1"
	invalid := f.record
	invalid.Caddy = "{ invalid_directive }"
	require.Error(t, f.reconcile(ctx, []api.Replica{invalid, observed(blue), observed(green)}, req))
	f.check(t, "blue")
	savedPath := f.caddyfilePath
	f.caddyfilePath = filepath.Join(t.TempDir(), "missing", "Caddyfile")
	require.ErrorContains(t, f.reconcile(ctx, records, req), "save loaded")
	f.check(t, "green")
	f.caddyfilePath = savedPath
	require.NoError(t, f.reconcile(ctx, records, req))
	f.check(t, "green")
	saved, err := os.ReadFile(savedPath)
	require.NoError(t, err)
	require.NotContains(t, string(saved), strings.TrimPrefix(old.URL, "http://"))
	require.Contains(t, string(saved), strings.TrimPrefix(greenServer.URL, "http://"))
	require.NoError(t, f.cmd.Process.Kill())
	_ = f.cmd.Wait()
	cmd := exec.Command("caddy", "run", "--config", savedPath)
	cmd.Env = f.cmd.Env
	runProcess(t, cmd)
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(f.url, "http://"), "/"), time.Second)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond)
	f.check(t, "green")
	restarted := testController(t, f.client.socketPath)
	restarted.caddyfilePath = savedPath
	require.NoError(t, restarted.generateAndLoadCaddyfile(ctx, records))
	f.check(t, "green")
	require.NoError(t, restarted.reconcile(ctx, records, req))
	greenServer.Close()
	require.ErrorContains(t, restarted.reconcile(ctx, records, req), "connect to replacement")
	require.NoError(t, restarted.generateAndLoadCaddyfile(ctx, records[:2]))
	f.check(t, "blue")
}

type rolloutClient struct {
	api.ContainerOperations
	deploy.Client
	old              *httptest.Server
	green            api.MachineServiceContainer
	readers          []ingressFixture
	creates          int
	stopped, removed bool
	interrupt        context.CancelFunc
}

func (c *rolloutClient) OnMachine(_, _, _ string) api.ContainerOperations { return c }
func (c *rolloutClient) GetDomain(context.Context) (api.ClusterDomain, error) {
	return api.ClusterDomain{}, api.ErrNotFound
}

func (c *rolloutClient) CreateContainer(context.Context, string, api.ServiceSpec) (api.CreateContainerResponse, error) {
	c.creates++
	return api.CreateContainerResponse{CreateResponse: container.CreateResponse{ID: "green"}, Name: "green"}, nil
}
func (c *rolloutClient) StartContainer(context.Context, string) error { return nil }
func (c *rolloutClient) WaitContainerHealthy(ctx context.Context, id string, _ api.WaitContainerHealthyOptions) error {
	if id != "green" {
		return fmt.Errorf("unexpected wait for %s", id)
	}
	if c.interrupt != nil {
		c.interrupt()
		c.interrupt = nil
		return ctx.Err()
	}
	if !c.green.Container.Healthy() {
		return fmt.Errorf("green still starting")
	}
	return nil
}

func (c *rolloutClient) StopContainer(_ context.Context, id string, _ container.StopOptions) error {
	if id != "blue" {
		return fmt.Errorf("unexpected stop %s", id)
	}
	c.stopped = true
	c.old.Close()
	return nil
}

func (c *rolloutClient) RemoveContainer(_ context.Context, id string, _ container.RemoveOptions) error {
	if id != "blue" {
		return fmt.Errorf("unexpected removal %s", id)
	}
	c.removed = true
	return nil
}

func (c *rolloutClient) InspectContainer(context.Context, string) (api.MachineServiceContainer, error) {
	return c.green, nil
}

func (c *rolloutClient) DrainBackend(ctx context.Context, oldID string, green api.MachineServiceContainer, proxies []string) error {
	if len(proxies) != 2 || proxies[0] != "east" || proxies[1] != "west" {
		return fmt.Errorf("wrong ingress owners %v", proxies)
	}
	for _, reader := range c.readers {
		_, err := NewServer(reader.service, func(context.Context) ([]api.ServiceContainer, error) {
			proxy := newContainer("127.0.0.1")
			proxy.ID = reader.record.ID
			return []api.ServiceContainer{proxy}, nil
		}).DrainBackend(ctx, &pb.DrainBackendRequest{
			ServiceId: green.Container.ServiceID(), OldId: oldID,
			ReplacementId: green.Container.ID, ReplacementIp: green.Container.UncloudNetworkIP().String(),
			ReplacementMachine: green.MachineID, ReplacementPorts: green.Container.Config.Labels[api.LabelServicePorts],
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func TestRollingDeployment(t *testing.T) {
	if _, err := exec.LookPath("caddy"); err != nil {
		t.Skip("requires caddy")
	}
	for _, mode := range []string{api.ServiceModeGlobal, api.ServiceModeReplicated} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			old, blue := backend(t, "blue")
			_, green := backend(t, "green")
			ports, err := green.Container.ServicePorts()
			require.NoError(t, err)
			spec := api.ServiceSpec{Name: "web", Mode: mode, Container: api.ContainerSpec{Image: "web:green"}, Ports: ports}
			blue.Container.ServiceSpec = spec.Clone()
			blue.Container.ServiceSpec.Container.Image = "web:blue"
			green.Container.State.Health = &container.Health{Status: container.Healthy}
			east, west := startIngress(t), startIngress(t)
			cli := &rolloutClient{old: old, green: api.MachineServiceContainer{MachineID: "app", Container: green.Container}, readers: []ingressFixture{east, west}}
			for _, f := range cli.readers {
				require.NoError(t, f.generateAndLoadCaddyfile(ctx, []api.Replica{f.record, observed(blue)}))
				f.check(t, "blue")
				f.store = testwaypost.View(t, map[string][]api.Replica{
					f.machineID: {f.record},
					"app":       {observed(blue), observed(green)},
				})
				f.service = NewService(filepath.Dir(f.caddyfilePath))
				f.service.controller = f.Controller
			}
			state := &scheduler.ClusterState{Proxies: []string{"east", "west"}, Machines: []*scheduler.Machine{{Info: &pb.MachineInfo{Id: "app", Name: "app"}}}}
			svc := &api.Service{ID: "service", Name: "web", Mode: mode, Containers: []api.MachineServiceContainer{{MachineID: "app", Container: blue.Container}}}
			run := func(ctx context.Context) (deploy.ServicePlan, error) {
				state.Services = map[string]api.Service{spec.Name: *svc}
				plan, err := deploy.PlanServiceWithState(ctx, cli, state, spec, deploy.Options{})
				if err != nil {
					return plan, err
				}
				return plan, plan.Execute(ctx, cli)
			}
			cli.green.Container.State.Health.Status = container.Starting
			attempt, interrupt := context.WithCancel(ctx)
			defer interrupt()
			cli.interrupt = interrupt
			plan, err := run(attempt)
			require.ErrorIs(t, err, context.Canceled)
			cli.green.Container.ServiceSpec = plan.Spec
			svc.Containers = append(svc.Containers, cli.green)
			_, err = run(ctx)
			require.ErrorContains(t, err, "still starting")
			require.False(t, cli.stopped)
			cli.green.Container.State.Health.Status = container.Healthy
			path := west.caddyfilePath
			west.caddyfilePath = filepath.Join(t.TempDir(), "missing", "Caddyfile")
			_, err = run(ctx)
			require.ErrorContains(t, err, "save loaded")
			require.False(t, cli.stopped)
			require.False(t, cli.removed)
			east.check(t, "green")
			west.caddyfilePath = path
			_, err = run(ctx)
			require.NoError(t, err)
			require.True(t, cli.stopped)
			require.True(t, cli.removed)
			require.Equal(t, 1, cli.creates)
			east.check(t, "green")
			west.check(t, "green")
		})
	}
}

type beforePost struct {
	http.RoundTripper
	apply func()
}

func (b beforePost) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		b.apply()
	}
	return b.RoundTripper.RoundTrip(req)
}

// A timed-out load may still reach Caddy after the retry has completed.
func TestLateLoadCannotRestoreRetiredBackend(t *testing.T) {
	f := startIngress(t)
	initial, err := os.ReadFile(f.caddyfilePath)
	require.NoError(t, err)
	config := func(version string) string {
		body, err := f.client.Adapt(t.Context(), string(initial)+"\nhttp://"+site+" {\n respond "+version+"\n}\n")
		require.NoError(t, err)
		return body
	}
	old, current := config("old"), config("current")
	delayed := NewCaddyAdminClient(f.client.socketPath)
	delayed.client.Transport = beforePost{delayed.client.Transport, func() {
		require.NoError(t, f.client.LoadJSON(t.Context(), current))
		f.check(t, "current")
	}}
	err = delayed.LoadJSON(t.Context(), old)
	f.check(t, "current")
	require.ErrorContains(t, err, "412")
}

func TestLocalProxyInventory(t *testing.T) {
	req := &pb.DrainBackendRequest{ServiceId: "web", OldId: "old", ReplacementId: "new"}
	proxy := func(id string, running bool) api.ServiceContainer {
		var ctr api.ServiceContainer
		ctr.ContainerJSONBase = &container.ContainerJSONBase{ID: id, State: &container.State{Running: running}}
		return ctr
	}
	for _, tc := range []struct {
		name  string
		local []api.ServiceContainer
		err   error
		want  string
	}{
		{"no proxy", nil, nil, ""},
		{"unavailable", nil, fmt.Errorf("offline"), "offline"},
		{"stopped", []api.ServiceContainer{proxy("a", false)}, nil, "stopped"},
		{"ambiguous", []api.ServiceContainer{proxy("a", true), proxy("b", true)}, nil, "multiple"},
		{"not ready", []api.ServiceContainer{proxy("a", true)}, nil, "controller unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(&Service{}, func(context.Context) ([]api.ServiceContainer, error) { return tc.local, tc.err })
			reply, err := server.DrainBackend(t.Context(), req)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, reply)
				return
			}
			require.NoError(t, err)
			require.Equal(t, pb.DrainBackendResponse_NO_PROXY, reply.GetOutcome())
		})
	}
}
