package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/docker/cli/cli/streams"
	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/cli/config"
	"github.com/psviderski/uncloud/internal/machine/cluster"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/psviderski/uncloud/pkg/client/connector"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const DefaultContextName = "default"

type CLI struct {
	Config          *config.Config
	conn            *config.MachineConnection
	contextOverride string
}

// New creates a new CLI instance with the given config path or remote machine connection.
// If the connection is provided, the config is ignored for all operations which is useful for interacting with
// a cluster without creating a config.
// If a non-empty context name is given, it will override the current default.
func New(configPath string, conn *config.MachineConnection, contextName string) (*CLI, error) {
	if conn != nil {
		return &CLI{conn: conn}, nil
	}

	cfg, err := config.NewFromFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read Uncloud config: %w", err)
	}

	return &CLI{
		Config:          cfg,
		contextOverride: contextName,
	}, nil
}

func (cli *CLI) CreateContext(name string) error {
	if _, ok := cli.Config.Contexts[name]; ok {
		return fmt.Errorf("context '%s' already exists", name)
	}
	cli.Config.Contexts[name] = &config.Context{
		Name: name,
	}
	return cli.Config.Save()
}

func (cli *CLI) SetCurrentContext(name string) error {
	if _, ok := cli.Config.Contexts[name]; !ok {
		return api.ErrNotFound
	}
	cli.Config.CurrentContext = name
	return cli.Config.Save()
}

func (cli *CLI) ContextOverrideOrCurrent() string {
	if cli.contextOverride != "" {
		return cli.contextOverride
	}
	if cli.Config != nil {
		return cli.Config.CurrentContext
	}
	return ""
}

func (cli *CLI) Waypost() (dir, entry string) {
	dir, entry = os.Getenv("UNCLOUD_WAYPOST_DIR"), os.Getenv("UNCLOUD_WAYPOST_ENTRY")
	if dir != "" || entry != "" {
		if dir == "" || entry == "" {
			return "", ""
		}
		return dir, entry
	}
	if cli.conn != nil || cli.Config == nil {
		return "", ""
	}
	cfg := cli.Config.Contexts[cli.ContextOverrideOrCurrent()]
	if cfg == nil || cfg.WaypostDir == "" {
		return "", ""
	}
	return cfg.WaypostDir, cfg.Entry
}

// DirectConnection identifies the destination shown when confirming a deployment.
func (cli *CLI) DirectConnection() string {
	if _, entry := cli.Waypost(); entry != "" {
		return "waypost://" + entry
	}
	if cli.conn != nil {
		return cli.conn.String()
	}
	return ""
}

// ConnectCluster connects to a cluster using the context override or the current context if not specified.
// If the CLI was initialised with a machine connection, the config is ignored and the connection is used instead.
func (cli *CLI) ConnectCluster(ctx context.Context) (*client.Client, error) {
	return cli.ConnectClusterWithOptions(ctx, ConnectOptions{
		// Default to showing progress for CLI usage.
		ShowProgress: true,
	})
}

// ConnectClusterWithOptions connects to a cluster with the given options.
// If the CLI was initialised with a machine connection, the config is ignored and the connection is used instead.
// If the CLI has an override context, it is used instead of the current default.
// Options are useful when using the CLI as a library where you may want to disable visual feedback.
func (cli *CLI) ConnectClusterWithOptions(ctx context.Context, opts ConnectOptions) (*client.Client, error) {
	dir, entry := os.Getenv("UNCLOUD_WAYPOST_DIR"), os.Getenv("UNCLOUD_WAYPOST_ENTRY")
	if dir != "" || entry != "" {
		return client.Visit(ctx, dir, entry)
	}
	if cli.conn != nil {
		return ConnectCluster(ctx, *cli.conn, opts)
	}

	if len(cli.Config.Contexts) == 0 {
		return nil, fmt.Errorf(
			"no cluster contexts found in the Uncloud config (%s). "+
				"Please initialise a cluster with 'uncloud machine init' first",
			cli.Config.Path(),
		)
	}

	contextName := cli.contextOverride
	if contextName == "" {
		// If the cluster is not specified, use the current cluster if set.
		if cli.Config.CurrentContext == "" {
			return nil, fmt.Errorf(
				"the current cluster context is not set in the Uncloud config (%s). "+
					"Please specify the context with the '--context' flag or set 'current_context' in the config",
				cli.Config.Path(),
			)
		}
		if _, ok := cli.Config.Contexts[cli.Config.CurrentContext]; !ok {
			return nil, fmt.Errorf(
				"current cluster context '%s' not found in the Uncloud config (%s). "+
					"Please specify the context with the '--context' flag or update 'current_context' in the config",
				cli.Config.CurrentContext,
				cli.Config.Path(),
			)
		}
		contextName = cli.Config.CurrentContext
	}

	cfg, ok := cli.Config.Contexts[contextName]
	if !ok {
		return nil, fmt.Errorf("cluster context '%s' not found in the Uncloud config (%s)",
			contextName, cli.Config.Path())
	}
	if cfg.WaypostDir != "" {
		return connectWaypost(ctx, cfg)
	}
	if len(cfg.Connections) == 0 {
		return nil, fmt.Errorf(
			"no connection configurations found for cluster context '%s' in the Uncloud config (%s)",
			contextName, cli.Config.Path(),
		)
	}

	// Try each connection in order until one succeeds.
	var lastErr error
	for _, conn := range cfg.Connections {
		var c *client.Client
		c, lastErr = ConnectCluster(ctx, conn, opts)
		if lastErr == nil {
			return c, nil
		}
	}

	return nil, fmt.Errorf("failed to connect to cluster context '%s': "+
		"all connections (%d) in the Uncloud config (%s) failed; last error: %w",
		contextName, len(cfg.Connections), cli.Config.Path(), lastErr)
}

func connectWaypost(ctx context.Context, cfg *config.Context) (*client.Client, error) {
	var lastErr error
	if cfg.Entry != "" {
		c, err := client.Visit(ctx, cfg.WaypostDir, cfg.Entry)
		if err == nil || ctx.Err() != nil {
			return c, err
		}
		lastErr = err
	}

	machines, err := waypost.LocalAssignments(ctx, cfg.WaypostDir)
	if err != nil {
		return nil, err
	}
	if len(machines) == 0 {
		return nil, fmt.Errorf("no machines in the signed invitation")
	}
	delete(machines, cfg.Entry)
	for _, id := range slices.Sorted(maps.Keys(machines)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c, err := client.Visit(ctx, cfg.WaypostDir, id)
		if err == nil {
			cfg.Entry = id
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

type MachineOptions struct {
	Context            string
	MachineName        string
	Network            netip.Prefix
	PublicIP           *netip.Addr
	RemoteMachine      *RemoteMachine
	SkipInstall        bool
	AutoConfirm        bool
	WireguardEndpoints []*pb.IPPort
	WireguardMTU       int
	WireguardPort      int
}

// EnrollMachine creates a network when Network is set and otherwise extends
// the current one. Both commands return a direct visit through the new member.
func (cli *CLI) EnrollMachine(ctx context.Context, opts MachineOptions) (*client.Client, error) {
	name := cli.ContextOverrideOrCurrent()
	var members map[string]*pb.MachineInfo
	var cfg *config.Context
	var err error
	if opts.Network.IsValid() {
		name, err = cli.newContextName(opts.Context)
		if err != nil {
			return nil, err
		}
		dir, err := NewOperator(ctx, cli.Config.Path())
		if err != nil {
			return nil, err
		}
		cfg = &config.Context{Name: name, WaypostDir: dir, Network: opts.Network.String()}
	} else {
		cfg = cli.Config.Contexts[name]
		if cfg == nil || cfg.WaypostDir == "" {
			return nil, fmt.Errorf("adding a machine requires an operator context")
		}
		opts.Network, err = netip.ParsePrefix(cfg.Network)
		if err != nil {
			return nil, fmt.Errorf("read cluster network: %w", err)
		}
		members, err = cli.members(ctx)
		if err != nil {
			return nil, err
		}
	}
	remote, err := provisionOrConnectRemoteMachine(ctx, opts.RemoteMachine, opts.SkipInstall)
	if err != nil {
		return nil, err
	}
	defer remote.Close()
	info, err := Enroll(ctx, cfg.WaypostDir, remote, opts.RemoteMachine.Host, members, opts)
	if err != nil {
		return nil, err
	}

	cfg.Entry = info.Id
	cli.Config.Contexts[name] = cfg
	if members == nil {
		cli.Config.CurrentContext = name
	}
	if err = cli.Config.Save(); err != nil {
		return nil, fmt.Errorf("save context after enrolling %s: %w", info.Name, err)
	}
	fmt.Printf("Machine '%s' joined cluster '%s'.\n", info.Name, name)
	return client.Visit(ctx, cfg.WaypostDir, info.Id)
}

// Read allocations from the operator's signed directory. The entry can
// supply later display names but cannot release a disconnected peer's subnet.
func (cli *CLI) members(ctx context.Context) (map[string]*pb.MachineInfo, error) {
	entry, err := cli.ConnectCluster(ctx)
	if err != nil {
		return nil, err
	}
	defer entry.Close()
	entries := entry.Assignments()
	if entries == nil {
		return nil, fmt.Errorf("adding a machine requires an operator context")
	}
	members, err := store.DecodeAssignments(entries)
	if err != nil {
		return nil, err
	}
	current, err := entry.ListMachines(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, m := range current {
		if signed := members[m.Machine.Id]; signed != nil {
			signed.Name = m.Machine.Name
		}
	}
	return members, nil
}

// NewOperator creates the operator's network identity beside the CLI configuration.
func NewOperator(ctx context.Context, configPath string) (string, error) {
	parent, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "operator-")
	if err != nil {
		return "", err
	}
	_, err = waypost.Key(ctx, dir)
	return dir, err
}

// Enroll is shared by SSH and ucind. Only the operator chooses assignments.
func Enroll(ctx context.Context, dir string, remote *client.Client, host string, members map[string]*pb.MachineInfo, opts MachineOptions) (*pb.MachineInfo, error) {
	prepare := func() (*pb.MachineOffer, error) {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return remote.PrepareMachine(ctx, &pb.PrepareMachineRequest{
			WireguardPort: int32(opts.WireguardPort), WireguardEndpoints: opts.WireguardEndpoints,
			DetectPublicIp: opts.PublicIP != nil && !opts.PublicIP.IsValid(),
		}, grpc.WaitForReady(true))
	}
	offer, err := prepare()
	if err != nil {
		return nil, fmt.Errorf("prepare machine: %w", err)
	}
	if current := offer.Machine; current.Id != "" {
		if members[current.Id] != nil {
			return nil, fmt.Errorf("machine is already a member of this cluster (%s)", current.Name)
		}
		if !opts.AutoConfirm {
			if err := promptResetMachine(ctx); err != nil {
				return nil, err
			}
		}
		fmt.Println("Resetting the remote machine...")
		if err := remote.ResetForEnrollment(ctx); err != nil {
			return nil, fmt.Errorf("reset remote machine: %w", err)
		}
		offer, err = prepare()
		if err != nil {
			return nil, fmt.Errorf("prepare machine after reset: %w", err)
		}
		if offer.Machine.Id != "" {
			return nil, fmt.Errorf("machine is still configured after reset")
		}
	}
	info := offer.Machine
	info.Name = opts.MachineName
	info.Network.WireguardMtu = int32(opts.WireguardMTU)
	if opts.PublicIP != nil && opts.PublicIP.IsValid() {
		info.PublicIp = pb.NewIP(*opts.PublicIP)
	}
	if err := cluster.Assign(opts.Network, slices.Collect(maps.Values(members)), info); err != nil {
		return nil, err
	}

	ip, err := netip.ParseAddr(host)
	if err != nil {
		ep, err := info.Network.Endpoints[0].ToAddrPort()
		if err != nil {
			return nil, err
		}
		ip = ep.Addr()
	}
	assignment, err := proto.Marshal(info)
	if err != nil {
		return nil, err
	}
	invite, err := waypost.Admit(ctx, dir, info.Id, offer.WaypostKey, netip.AddrPortFrom(ip, 9901).String(), base64.StdEncoding.EncodeToString(assignment))
	if err != nil {
		return nil, fmt.Errorf("invite machine %s: %w", info.Name, err)
	}
	if _, err := remote.InstallInvitation(ctx, wrapperspb.Bytes(invite)); err != nil {
		return nil, fmt.Errorf("install invitation on %s: %w", info.Name, err)
	}
	return info, nil
}

// newContextName returns a unique name for a new cluster context. If the provided name is not DefaultContextName,
// and it's already taken, an error is returned. If the name is not provided or is DefaultContextName, the first
// available name "default[-N]" is returned.
func (cli *CLI) newContextName(name string) (string, error) {
	if name == "" {
		name = DefaultContextName
	}

	if _, exists := cli.Config.Contexts[name]; !exists {
		return name, nil
	}

	// If non-default context already exists, error out.
	if name != DefaultContextName {
		return "", fmt.Errorf("cluster context '%s' already exists", name)
	}

	// The default context already exists, generate a numbered suffix to make it unique.
	for i := 1; ; i++ {
		name = fmt.Sprintf("%s-%d", DefaultContextName, i)
		if _, exists := cli.Config.Contexts[name]; !exists {
			return name, nil
		}
	}
}

// provisionOrConnectRemoteMachine installs the Uncloud daemon and dependencies on the remote machine over SSH and
// returns a machine API client to interact with the machine. The client should be closed after use by the caller.
// If skipInstall is true, the installation step is skipped, and it is assumed that the Uncloud daemon and dependencies
// are already installed and running.
func provisionOrConnectRemoteMachine(
	ctx context.Context, remoteMachine *RemoteMachine, skipInstall bool,
) (*client.Client, error) {
	if !skipInstall {
		if err := provisionMachine(ctx, remoteMachine); err != nil {
			return nil, fmt.Errorf("provision machine: %w", err)
		}
	}
	return connector.FreshSSH(remoteMachine.SSHConnectorConfig)
}

// SetClusterContextIfUnset sets the cluster context override only if no --context flag was used
// and no --connect direct connection is active.
func (cli *CLI) SetClusterContextIfUnset(name string) {
	if name == "" || cli.contextOverride != "" || cli.conn != nil {
		return
	}
	cli.contextOverride = name
}

// ProgressOut returns an output stream for progress writer.
func (cli *CLI) ProgressOut() *streams.Out {
	return streams.NewOut(os.Stdout)
}
