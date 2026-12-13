package machine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/sockets"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/docker"
	"github.com/psviderski/uncloud/internal/grpcshutdown"
	"github.com/psviderski/uncloud/internal/grpcversion"
	"github.com/psviderski/uncloud/internal/journal"
	"github.com/psviderski/uncloud/internal/machine/caddyconfig"
	"github.com/psviderski/uncloud/internal/machine/dns"
	machinedocker "github.com/psviderski/uncloud/internal/machine/docker"
	"github.com/psviderski/uncloud/internal/machine/network"
	"github.com/psviderski/uncloud/internal/machine/osinfo"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/internal/version"
	"github.com/psviderski/uncloud/pkg/api"

	"golang.org/x/sync/errgroup"
	"golang.zx2c4.com/wireguard/wgctrl"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// DefaultClusterAPISockPath is the default path to the Unix socket for the client-facing API.
	DefaultClusterAPISockPath = "/run/uncloud/api/uncloud.sock"
	DefaultSockGroup          = "uncloud"
	// DefaultCaddyAdminSockPath is the default path to the Caddy admin socket for validating the generated Caddy
	// reverse proxy configuration.
	DefaultCaddyAdminSockPath = "/run/uncloud/caddy/admin.sock"

	// apiStreamsGracePeriod is how long open API streams can run on shutdown before they're cancelled.
	apiStreamsGracePeriod = 5 * time.Second
	// apiServersStopTimeout is how long the API servers can stop gracefully before they're forcefully stopped.
	apiServersStopTimeout = 15 * time.Second
)

type Config struct {
	// DataDir is the directory where the machine stores its persistent state. Default is /var/lib/uncloud.
	DataDir string
	// ClusterAPISockPath is the path to the Unix socket for the client-facing API.
	ClusterAPISockPath string
	// ClusterAPIListener is an optional pre-bound listener for the client-facing API.
	// If set, Run takes ownership of it and closes it on shutdown or startup failure.
	ClusterAPIListener net.Listener

	// DockerClient manages system and user containers using the local Docker daemon.
	DockerClient *client.Client

	// DNSUpstreams specifies the upstream DNS servers for the embedded internal DNS server.
	DNSUpstreams []netip.AddrPort
}

// SetDefaults returns a new Config with default values set where not provided.
func (c *Config) SetDefaults() (*Config, error) {
	// Copy c into a new Config to avoid modifying the original.
	cfg := *c

	if cfg.DataDir == "" {
		cfg.DataDir = "/var/lib/uncloud"
	}
	if cfg.ClusterAPISockPath == "" && cfg.ClusterAPIListener == nil {
		cfg.ClusterAPISockPath = DefaultClusterAPISockPath
	}

	if cfg.DockerClient == nil {
		cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
		if err != nil {
			return nil, fmt.Errorf("create Docker client: %w", err)
		}
		cfg.DockerClient = cli
	}

	return &cfg, nil
}

type Machine struct {
	pb.UnimplementedMachineServer
	pb.UnimplementedObservationsServer
	postDir   string
	invited   chan struct{}
	postReady chan struct{}

	config Config
	state  *State
	// started is closed when the local API is ready to serve requests.
	started chan struct{}
	// networkReady is closed when the Docker network is configured and ready for containers.
	networkReady chan struct{}
	// clusterReady is closed when the machine can serve cluster requests.
	clusterReady chan struct{}
	// resetting is true when the machine is being reset.
	resetting bool
	// stop cancels the Run method context to stop the machine gracefully.
	stop func()

	wgnet              *network.WireGuardNetwork
	syncMachineTrigger chan struct{}
	store              *store.Store
	// dockerService provides high-level operations for managing Docker containers.
	dockerService *machinedocker.Service
	// caddyService provides methods to interact with the Caddy configuration on the machine.
	caddyService *caddyconfig.Service

	clusterAPIServer *grpc.Server
	// streamCanceller ends the streams still open on the API server during shutdown.
	streamCanceller *grpcshutdown.StreamCanceller

	// mu protects the Machine from concurrent reads and writes.
	mu sync.Mutex
}

func NewMachine(config *Config) (*Machine, error) {
	config, err := config.SetDefaults()
	if err != nil {
		return nil, fmt.Errorf("set default config values: %w", err)
	}

	// Load the existing machine state or create a new one.
	statePath := StatePath(config.DataDir)
	state, err := ParseState(statePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("load machine state: %w", err)
		}
		// Generate an empty machine config with a new key pair.
		slog.Info("Machine state file not found, creating a new one.", "path", statePath)
		privKey, pubKey, kErr := network.NewMachineKeys()
		if kErr != nil {
			return nil, fmt.Errorf("generate machine keys: %w", kErr)
		}
		slog.Info("Generated machine key pair.", "pubkey", pubKey)

		state = &State{
			Network: &network.Config{
				PrivateKey: privKey,
				PublicKey:  pubKey,
			},
		}
		state.SetPath(statePath)
		if err = state.Save(); err != nil {
			return nil, fmt.Errorf("save machine state: %w", err)
		}
	}

	dockerService := machinedocker.NewService(config.DockerClient, config.DataDir)

	streamCanceller := grpcshutdown.NewStreamCanceller()
	clusterAPIServer := grpc.NewServer(
		grpc.UnaryInterceptor(grpcversion.ServerUnaryInterceptor),
		grpc.ChainStreamInterceptor(grpcversion.ServerStreamInterceptor, streamCanceller.Interceptor),
	)
	m := &Machine{
		config:             *config,
		state:              state,
		started:            make(chan struct{}),
		networkReady:       make(chan struct{}),
		clusterReady:       make(chan struct{}),
		syncMachineTrigger: make(chan struct{}, 1),
		store:              store.New(),
		dockerService:      dockerService,
		caddyService:       caddyconfig.NewService(filepath.Join(config.DataDir, "caddy")),

		clusterAPIServer: clusterAPIServer,
		streamCanceller:  streamCanceller,
	}

	dockerServer := machinedocker.NewServer(dockerService, m.IP, func() string { return m.state.ID }, machinedocker.ServerOptions{
		NetworkReady:        m.IsNetworkReady,
		WaitForNetworkReady: m.WaitForNetworkReady,
	})
	caddyServer := caddyconfig.NewServer(m.caddyService, func(ctx context.Context) ([]api.ServiceContainer, error) {
		local, err := dockerService.ListServiceContainers(ctx, caddyconfig.CaddyServiceName)
		return slices.DeleteFunc(local, api.ServiceContainer.IsHook), err
	})

	pb.RegisterMachineServer(clusterAPIServer, m)
	pb.RegisterObservationsServer(clusterAPIServer, m)
	pb.RegisterDockerServer(clusterAPIServer, dockerServer)
	pb.RegisterCaddyServer(clusterAPIServer, caddyServer)

	m.postDir = filepath.Join(config.DataDir, "waypost")
	m.invited = make(chan struct{})
	m.postReady = make(chan struct{})
	if _, err := os.Stat(filepath.Join(m.postDir, "invite")); err == nil {
		close(m.invited)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return m, nil
}

// Started returns a channel that is closed when the local API is ready to serve requests.
func (m *Machine) Started() <-chan struct{} {
	return m.started
}

// Initialised returns true if the machine has been configured as a member of a cluster,
// either by initialising a new cluster on it or joining an existing one.
func (m *Machine) Initialised() bool {
	m.state.mu.RLock()
	defer m.state.mu.RUnlock()

	return m.state.ID != ""
}

// IP returns the machine IPv4 address in the cluster network which is the first address in the machine subnet.
func (m *Machine) IP() netip.Addr {
	if !m.Initialised() {
		return netip.Addr{}
	}

	return network.MachineIP(m.state.Network.Subnet)
}

func newReader(view pb.ObservationsServer) *grpc.Server {
	// Register only the read API. New operator methods stay private by default.
	readServer := grpc.NewServer(grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error {
		return status.Error(codes.PermissionDenied, "operator access required")
	}))
	pb.RegisterObservationsServer(readServer, view)
	return readServer
}

func (m *Machine) Run(ctx context.Context) error {
	// Create a cancellable context for the Run method to allow stopping the machine gracefully.
	ctx, m.stop = context.WithCancel(ctx)

	// Take over the systemd-activated socket for the cluster API if provided, otherwise bind to the configured
	// Unix socket path.
	clusterAPIListener := m.config.ClusterAPIListener
	clusterAPISockPath := m.config.ClusterAPISockPath
	if clusterAPIListener != nil {
		if clusterAPIListener.Addr().Network() == "unix" {
			clusterAPISockPath = clusterAPIListener.Addr().String()
		} else {
			clusterAPISockPath = ""
		}
		defer clusterAPIListener.Close()
	}

	sockGID, err := socketGID()
	if err != nil {
		return err
	}
	// systemd can create both directories as root before the daemon starts.
	if clusterAPISockPath == DefaultClusterAPISockPath {
		if err = prepareUnixSocketDirectory("/run/uncloud", sockGID); err != nil {
			return err
		}
	}
	if clusterAPISockPath != "" {
		if err = prepareUnixSocketDirectory(filepath.Dir(clusterAPISockPath), sockGID); err != nil {
			return err
		}
	}

	// Docker dependency is essential for the machine to function. Block until it's ready.
	if err := docker.WaitDaemonReady(ctx, m.config.DockerClient); err != nil {
		return fmt.Errorf("wait for Docker daemon: %w", err)
	}
	defer m.config.DockerClient.Close()

	if clusterAPIListener == nil {
		clusterAPIListener, err = sockets.NewUnixSocket(clusterAPISockPath, sockGID)
		if err != nil {
			return fmt.Errorf("listen cluster API Unix socket %q: %w", clusterAPISockPath, err)
		}
		defer clusterAPIListener.Close()
	}

	if err := os.MkdirAll(m.postDir, 0o700); err != nil {
		return err
	}
	operator, err := sockets.NewUnixSocketWithOpts(filepath.Join(m.postDir, "operator.sock"), sockets.WithChmod(0o600))
	if err != nil {
		return fmt.Errorf("listen for Waypost operator: %w", err)
	}
	defer operator.Close()
	reader, err := sockets.NewUnixSocketWithOpts(filepath.Join(m.postDir, "read.sock"), sockets.WithChmod(0o600))
	if err != nil {
		return fmt.Errorf("listen for Waypost readers: %w", err)
	}
	defer reader.Close()

	errGroup, ctx := errgroup.WithContext(ctx)
	// Keep the transport alive until the API has answered the Reset RPC.
	postCtx, stopPost := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPost()
	errGroup.Go(func() error { return m.runWaypost(postCtx) })
	readServer := newReader(m)
	errGroup.Go(func() error { return readServer.Serve(reader) })

	api := newOperatorServer(ctx, m.clusterAPIServer, m.config.DockerClient)
	for _, listener := range []net.Listener{clusterAPIListener, operator} {
		errGroup.Go(func() error {
			slog.Info("Starting cluster API server.", "path", listener.Addr().String())
			if err := api.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve cluster API: %w", err)
			}
			return nil
		})
	}
	// Signal that the machine is ready.
	close(m.started)

	errGroup.Go(func() error {
		select {
		case <-m.postReady:
			return m.runCluster(ctx)
		case <-ctx.Done():
			return nil
		}
	})

	// Shutdown goroutine.
	errGroup.Go(func() error {
		<-ctx.Done()
		readServer.Stop()
		// Let in-flight requests such as Reset finish, then end long-running streams such as watches and followed
		// logs. Graceful stop would otherwise wait for them until clients disconnect.
		cancelStreams := time.AfterFunc(apiStreamsGracePeriod, m.streamCanceller.Cancel)
		defer cancelStreams.Stop()
		slog.Info("Stopping cluster API server.")
		stopCtx, cancel := context.WithTimeout(context.Background(), apiServersStopTimeout)
		defer cancel()
		if err := api.Shutdown(stopCtx); err != nil {
			slog.Warn("Forcing cluster API shutdown.", "err", err)
			api.Close()
		}
		m.clusterAPIServer.Stop()
		stopPost()
		slog.Info("Cluster API server stopped.")

		return nil
	})

	err = errGroup.Wait()

	// Clean up the machine data and resources if the machine shutdown was initiated by a reset.
	if m.resetting {
		slog.Info("Cleaning up machine data and resources.")
		if cleanupErr := m.cleanup(); cleanupErr != nil {
			slog.Error("Failed to clean up machine data and resources.", "err", cleanupErr)
		}
	}

	return err
}

// socketGID returns the uncloud group ID, or the root group ID if the uncloud group does not exist.
func socketGID() (int, error) {
	gid := 0 // Fall back to the root group if the uncloud group is not found.
	group, err := user.LookupGroup(DefaultSockGroup)
	if err != nil {
		//goland:noinspection GoTypeAssertionOnErrors
		if _, ok := err.(user.UnknownGroupError); ok {
			slog.Info(
				"Specified group not found, using root group for API sockets.",
				"group", DefaultSockGroup,
			)
		} else {
			return 0, fmt.Errorf("lookup %q group ID (GID): %w", DefaultSockGroup, err)
		}
	} else {
		gid, err = strconv.Atoi(group.Gid)
		if err != nil {
			return 0, fmt.Errorf("parse %q group ID (GID) %q: %w", DefaultSockGroup, group.Gid, err)
		}
	}

	return gid, nil
}

// prepareUnixSocketDirectory ensures the socket's parent directory has the intended group and permissions.
func prepareUnixSocketDirectory(parent string, gid int) error {
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return fmt.Errorf("create directory %q: %w", parent, err)
	}
	if err := os.Chown(parent, -1, gid); err != nil {
		return fmt.Errorf("chown directory %q: %w", parent, err)
	}
	// MkdirAll preserves the mode of an existing directory. A Docker container may have created the bind-mount source
	// first, so apply the intended mode explicitly.
	if err := os.Chmod(parent, 0o750); err != nil {
		return fmt.Errorf("chmod directory %q: %w", parent, err)
	}

	return nil
}

// cleanup removes the machine resources and persistent state.
func (m *Machine) cleanup() error {
	var errs []error

	// Run has joined every cluster task before reset gets here.
	if m.wgnet != nil {
		if err := m.cleanupCluster(); err != nil {
			errs = append(errs, fmt.Errorf("cleanup cluster resources: %w", err))
		}
	}

	if err := os.RemoveAll(m.config.DataDir); err != nil {
		errs = append(errs,
			fmt.Errorf("remove data directory with persistent machine state '%s': %w", m.config.DataDir, err))
	} else {
		slog.Info("Removed data directory storing persistent machine state.", "path", m.config.DataDir)
	}

	return errors.Join(errs...)
}

// checkDNSPortAvailable verifies that DNS port 53/udp is available for Uncloud's embedded DNS service.
func checkDNSPortAvailable() error {
	addr := &net.UDPAddr{
		IP:   net.IPv4(127, 0, 0, 210), // Use a unique loopback address to avoid conflicts.
		Port: dns.Port,
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("DNS port %d/udp is already in use by another service: %w. Uncloud needs this port "+
			"to run the embedded internal DNS service on WireGuard interface 'uncloud'. Please reconfigure "+
			"any DNS servers (like dnsmasq, systemd-resolved, or named) that might be listening on all network "+
			"interfaces (0.0.0.0) on the machine and try again", dns.Port, err)
	}
	conn.Close()
	return nil
}

// endpointsToAddrPorts converts pb.IPPort endpoints to netip.AddrPort, skipping any that fail to parse.
func endpointsToAddrPorts(endpoints []*pb.IPPort) []netip.AddrPort {
	if len(endpoints) == 0 {
		return nil
	}
	addrPorts := make([]netip.AddrPort, 0, len(endpoints))
	for _, ep := range endpoints {
		ap, err := ep.ToAddrPort()
		if err != nil {
			continue
		}
		addrPorts = append(addrPorts, ap)
	}
	return addrPorts
}

// Info returns the machine configuration and runtime details.
func (m *Machine) Info(ctx context.Context) *pb.MachineInfo {
	// Best-effort fetch of the Docker engine version. It stays empty if the engine is unavailable.
	var dockerVersion string
	if m.dockerService != nil {
		v, err := m.dockerService.Client.ServerVersion(ctx)
		if err != nil {
			slog.Debug("Failed to get Docker engine version.", "err", err)
		} else {
			dockerVersion = v.Version
		}
	}

	hostname, _ := os.Hostname()
	osName := osinfo.PrettyName()
	kernelVersion := osinfo.KernelVersion()

	m.state.mu.RLock()
	defer m.state.mu.RUnlock()

	endpoints := make([]*pb.IPPort, len(m.state.Network.Endpoints))
	for i, ep := range m.state.Network.Endpoints {
		endpoints[i] = pb.NewIPPort(ep)
	}

	info := &pb.MachineInfo{
		Id:   m.state.ID,
		Name: m.state.Name,
		Network: &pb.NetworkConfig{
			Subnet:        pb.NewIPPrefix(m.state.Network.Subnet),
			ManagementIp:  pb.NewIP(m.state.Network.ManagementIP),
			Endpoints:     endpoints,
			PublicKey:     m.state.Network.PublicKey,
			WireguardPort: int32(m.state.Network.EffectiveWireGuardPort()),
			WireguardMtu:  int32(m.state.Network.MTU),
		},
		DaemonVersion: version.String(),
		DockerVersion: dockerVersion,
		Hostname:      hostname,
		Arch:          runtime.GOARCH,
		OsPrettyName:  osName,
		KernelVersion: kernelVersion,
	}

	if m.state.PublicIP.IsValid() {
		info.PublicIp = pb.NewIP(m.state.PublicIP)
	}

	return info
}

// ListMachines includes unreachable members. Only the owner link can report presence.
func (m *Machine) ListMachines(ctx context.Context, _ *emptypb.Empty) (*pb.ListMachinesResponse, error) {
	select {
	case <-m.clusterReady:
	default:
		return nil, status.Error(codes.Unavailable, "machine is not ready to serve cluster requests")
	}
	members, err := m.store.Members(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.ListMachinesResponse{Machines: members}, nil
}

func (m *Machine) InspectMachine(ctx context.Context, _ *emptypb.Empty) (*pb.InspectMachineResponse, error) {
	details := &pb.InspectMachineResponse{Machine: m.Info(ctx)}
	select {
	case <-m.postReady:
		samples, err := m.waypost().RTTs(ctx)
		if err != nil {
			return nil, fmt.Errorf("read peer round-trip times: %w", err)
		}
		details.Rtts = make(map[string]*durationpb.Duration, len(samples))
		for id, rtt := range samples {
			details.Rtts[id] = durationpb.New(rtt)
		}
	default:
	}
	return details, nil
}

// UpdateMachine updates the configuration of this machine in its local state (the source of truth) and syncs
// the result to the cluster store.
func (m *Machine) UpdateMachine(ctx context.Context, req *pb.UpdateMachineRequest) (*pb.UpdateMachineResponse, error) {
	if !m.Initialised() {
		return nil, status.Error(codes.FailedPrecondition, "machine is not configured as a cluster member")
	}

	if err := m.applyMachineUpdate(req); err != nil {
		return nil, err
	}

	m.requestMachineSync()

	info := m.Info(ctx)
	slog.Info("Machine configuration updated.", "id", info.Id, "name", info.Name)
	return &pb.UpdateMachineResponse{Machine: info}, nil
}

// applyMachineUpdate validates the request and applies it to the local machine state under the write lock,
// then persists the state to disk.
func (m *Machine) applyMachineUpdate(req *pb.UpdateMachineRequest) error {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()

	if req.Name != nil {
		if err := api.ValidateMachineName(*req.Name); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		// Check for duplicate names across the cluster, excluding this machine.
		if *req.Name != m.state.Name {
			machines, _, err := m.store.Machines()
			if err != nil {
				return status.Errorf(codes.Internal, "list machines: %v", err)
			}
			for _, other := range machines {
				if other.Id != m.state.ID && other.Name == *req.Name {
					return status.Errorf(codes.AlreadyExists, "machine with name '%s' already exists", *req.Name)
				}
			}
		}
		m.state.Name = *req.Name
	}

	if req.PublicIp != nil {
		// An empty IP signals removal of the public IP.
		if len(req.PublicIp.Ip) == 0 {
			m.state.PublicIP = netip.Addr{}
		} else {
			ip, err := req.PublicIp.ToAddr()
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "invalid public IP: %v", err)
			}
			m.state.PublicIP = ip
		}
	}

	if len(req.Endpoints) > 0 {
		endpoints := make([]netip.AddrPort, len(req.Endpoints))
		for i, ep := range req.Endpoints {
			ap, err := ep.ToAddrPort()
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "invalid endpoint: %v", err)
			}
			endpoints[i] = ap
		}
		m.state.Network.Endpoints = endpoints
	}

	if err := m.state.Save(); err != nil {
		return status.Errorf(codes.Internal, "save machine state: %v", err)
	}
	return nil
}

// IsNetworkReady returns true if the Docker network is ready for containers.
func (m *Machine) IsNetworkReady() bool {
	if !m.Initialised() {
		// If machine is not initialized, there's no network to check
		return false
	}

	// Check if network is ready by checking if the networkReady channel has been closed
	select {
	case <-m.networkReady:
		return true
	default:
		return false
	}
}

// WaitForNetworkReady waits for the Docker network to be ready for containers.
// It returns nil when the network is ready or an error if the context is cancelled.
func (m *Machine) WaitForNetworkReady(ctx context.Context) error {
	if !m.Initialised() {
		// If machine is not initialized, there's no network to wait for
		return nil
	}

	// Wait for network to be ready or context to be cancelled
	select {
	case <-m.networkReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InspectWireGuardNetwork retrieves the current WireGuard network configuration and peer status.
func (m *Machine) InspectWireGuardNetwork(
	_ context.Context, _ *emptypb.Empty,
) (*pb.InspectWireGuardNetworkResponse, error) {
	deviceName := network.WireGuardInterfaceName

	wg, err := wgctrl.New()
	if err != nil {
		return nil, fmt.Errorf("create WireGuard client: %w", err)
	}
	defer wg.Close()

	dev, err := wg.Device(deviceName)
	if err != nil {
		return nil, fmt.Errorf("get WireGuard device '%s': %w", deviceName, err)
	}

	peers := make([]*pb.WireGuardPeer, len(dev.Peers))
	for i, p := range dev.Peers {
		var lastHandshake *timestamppb.Timestamp
		if !p.LastHandshakeTime.IsZero() {
			lastHandshake = timestamppb.New(p.LastHandshakeTime)
		}

		allowedIPs := make([]string, len(p.AllowedIPs))
		for j, ip := range p.AllowedIPs {
			allowedIPs[j] = ip.String()
		}

		var endpoint string
		if p.Endpoint != nil {
			endpoint = p.Endpoint.String()
		}

		peers[i] = &pb.WireGuardPeer{
			PublicKey:         p.PublicKey[:],
			Endpoint:          endpoint,
			LastHandshakeTime: lastHandshake,
			ReceiveBytes:      p.ReceiveBytes,
			TransmitBytes:     p.TransmitBytes,
			AllowedIps:        allowedIPs,
		}
	}

	return &pb.InspectWireGuardNetworkResponse{
		InterfaceName: dev.Name,
		PublicKey:     dev.PublicKey[:],
		ListenPort:    int32(dev.ListenPort),
		Peers:         peers,
	}, nil
}

// Reset restores the machine to a clean state, scheduling a graceful shutdown and removing all cluster-related
// configuration and resource. The uncloud daemon will restart the machine if managed by systemd.
func (m *Machine) Reset(_ context.Context, _ *pb.ResetRequest) (*emptypb.Empty, error) {
	if !m.Initialised() {
		return nil, nil
	}

	// Check if the machine is already being reset to avoid concurrent resets.
	m.mu.Lock()
	if m.resetting {
		m.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "machine is already being reset")
	}
	m.resetting = true
	m.mu.Unlock()

	slog.Info("Resetting machine to a clean state.")
	// Trigger the machine shutdown. The resetting boolean informs the machine to clean up its resources on shutdown.
	// We can't clean up the resources synchronously here because this is an RPC call that depends on the running
	// gRPC server and network.
	m.stop()

	return &emptypb.Empty{}, nil
}

// ListReplicas uses the same local view as DNS and ingress.
func (m *Machine) ListReplicas(_ *emptypb.Empty, stream grpc.ServerStreamingServer[pb.ReplicaStatus]) error {
	replicas, _, err := m.store.Containers()
	if err != nil {
		return err
	}
	for _, replica := range replicas {
		status := &pb.ReplicaStatus{
			MachineId:     replica.MachineID,
			Id:            replica.ID,
			ServiceId:     replica.ServiceID,
			ServiceName:   replica.ServiceName,
			Mode:          replica.Mode,
			Image:         replica.Image,
			Ports:         replica.Ports,
			CustomIngress: replica.Caddy != "",
			Healthy:       replica.Healthy,
			Hook:          replica.Hook,
		}
		if replica.IP.IsValid() {
			status.Address = replica.IP.String()
		}
		if err := stream.Send(status); err != nil {
			return err
		}
	}
	return nil
}

// logsHeartbeatInterval is the interval at which heartbeat entries are sent when there are no logs to stream.
const logsHeartbeatInterval = 200 * time.Millisecond

// MachineLogs streams logs from a system service.
func (m *Machine) MachineLogs(
	req *pb.LogsRequest, stream grpc.ServerStreamingServer[pb.LogEntry],
) error {
	// TODO(miek): almost duplicate of docker/server.ContainerLogs
	ctx := stream.Context()

	opts := api.ServiceLogsOptions{
		Follow: req.Follow,
		Tail:   int(req.Tail),
		Since:  req.Since,
		Until:  req.Until,
	}

	var logsCh <-chan api.LogEntry
	var err error
	log := slog.With("stream_id", fmt.Sprintf("%p", stream)[2:])
	switch req.Id {
	case api.SystemServiceUncloud, api.SystemServiceDocker:
		// These run as systemd units whose names match the service name.
		logsCh, err = journal.Logs(ctx, req.Id, opts)
		log = log.With("unit", req.Id)
	default:
		return status.Errorf(codes.InvalidArgument, "unsupported system service %q; supported services: %s",
			req.Id, strings.Join(api.SystemServices, ", "))
	}
	if err != nil {
		if errdefs.IsNotFound(err) {
			return status.Error(codes.NotFound, err.Error())
		}
		return status.Errorf(codes.Internal, "get logs: %v", err)
	}

	log.Debug("Starting system service logs streaming.",
		"follow", req.Follow, "tail", req.Tail, "since", req.Since, "until", req.Until)

	// Heartbeats are needed only when following logs to let the client know when there are no new log entries
	// to allow it to advance the watermark of last received log timestamp.
	var heartbeatCh <-chan time.Time
	if req.Follow {
		heartbeatTicker := time.NewTicker(logsHeartbeatInterval)
		defer heartbeatTicker.Stop()
		heartbeatCh = heartbeatTicker.C
	}

	started := time.Now()
	lastSent := time.Time{}

	for {
		select {
		case entry, ok := <-logsCh:
			if !ok {
				// Channel closed, no more log entries.
				return nil
			}

			if entry.Err != nil {
				return status.Error(codes.Internal, entry.Err.Error())
			}

			pbEntry := &pb.LogEntry{
				Stream:    api.LogStreamTypeToProto(entry.Stream),
				Timestamp: timestamppb.New(entry.Timestamp),
				Message:   entry.Message,
			}
			if err = stream.Send(pbEntry); err != nil {
				return status.Errorf(codes.Internal, "send log entry: %v", err)
			}
			lastSent = entry.Timestamp

		case now := <-heartbeatCh:
			// Only send heartbeat if no log entries have been sent since the last heartbeat interval or
			// if no log entries have been sent at all for at least a heartbeat interval since starting.
			if now.Sub(lastSent) < logsHeartbeatInterval ||
				(lastSent.IsZero() && now.Sub(started) < logsHeartbeatInterval) {
				continue
			}

			// Use the timestamp one heartbeat in the past to be conservative. This reduces the chance of sending
			// a timestamp that is greater than a log entry currently being parsed but not yet sent, which would
			// cause the client to incorrectly believe it has received all logs up to that point.
			heartbeat := &pb.LogEntry{
				Stream:    pb.LogEntry_HEARTBEAT,
				Timestamp: timestamppb.New(now.Add(-logsHeartbeatInterval)),
			}
			if err = stream.Send(heartbeat); err != nil {
				return status.Errorf(codes.Internal, "send log stream heartbeat: %v", err)
			}
			lastSent = heartbeat.Timestamp.AsTime()

		case <-ctx.Done():
			return status.Error(codes.Canceled, ctx.Err().Error())
		}
	}
}
