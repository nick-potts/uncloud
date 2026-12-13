package machine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/psviderski/uncloud/api/pb"
	localdocker "github.com/psviderski/uncloud/internal/docker"
	"github.com/psviderski/uncloud/internal/machine/caddyconfig"
	"github.com/psviderski/uncloud/internal/machine/dns"
	"github.com/psviderski/uncloud/internal/machine/firewall"
	"github.com/psviderski/uncloud/internal/machine/metrics"
	"github.com/psviderski/uncloud/internal/machine/network"
	"golang.org/x/sync/errgroup"
)

// runCluster starts the local services after Waypost has verified our assignment.
func (m *Machine) runCluster(ctx context.Context) error {
	ingress, err := caddyconfig.NewController(m.state.ID, m.caddyService, DefaultCaddyAdminSockPath, m.store)
	if err != nil {
		return fmt.Errorf("create caddyconfig controller: %w", err)
	}
	resolver := dns.NewClusterResolver(m.store)
	server, err := dns.NewServer(m.IP(), m.state.Network.Subnet, resolver, m.config.DNSUpstreams)
	if err != nil {
		return fmt.Errorf("create embedded DNS server: %w", err)
	}
	m.wgnet, err = network.NewWireGuardNetwork()
	if err != nil {
		return fmt.Errorf("create WireGuard network: %w", err)
	}
	if err := firewall.ConfigureIptablesChains(m.state.Network.EffectiveWireGuardPort()); err != nil {
		return fmt.Errorf("configure iptables chains: %w", err)
	}
	if err := localdocker.WaitDaemonReady(ctx, m.config.DockerClient); err != nil {
		return fmt.Errorf("wait for Docker daemon: %w", err)
	}
	if err := m.dockerService.EnsureUncloudNetwork(ctx, m.state.Network.Subnet, m.state.Network.EffectiveMTU(), server.ListenAddr()); err != nil {
		return fmt.Errorf("ensure Docker network: %w", err)
	}
	close(m.networkReady)
	machines, changed, err := m.store.Machines()
	if err != nil {
		return err
	}

	group, ctx := errgroup.WithContext(ctx)
	start := func(name string, run func(context.Context) error) {
		group.Go(func() error {
			if err := run(ctx); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			return nil
		})
	}
	start("observations", m.store.Follow)
	ready := make(chan struct{})
	start("WireGuard", func(ctx context.Context) error {
		// Follow loads the last known profiles on its first local read. With no
		// other members it waits for a join, so use the assignment immediately.
		if len(machines) > 1 {
			select {
			case <-changed:
				machines, changed, err = m.store.Machines()
				if err != nil {
					return err
				}
			case <-ctx.Done():
				return nil
			}
		}
		if err := m.configurePeers(machines); err != nil {
			return err
		}
		close(ready)
		return m.runWireGuard(ctx, changed)
	})
	select {
	case <-ready:
	case <-ctx.Done():
		return group.Wait()
	}
	start("machine profile", m.runMachineSync)
	start("containers", m.syncDockerContainers)
	start("metrics", metrics.New(m.IP()).Run)
	start("DNS resolver", resolver.Run)
	start("DNS server", server.Run)
	start("Caddy", ingress.Run)
	close(m.clusterReady)
	return group.Wait()
}

func (m *Machine) runMachineSync(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.syncMachineTrigger:
			if err := m.syncMachineInfo(ctx); err != nil {
				slog.Error("Publish machine profile", "err", err)
			}
		}
	}
}

// requestMachineSync triggers an immediate sync of this machine's info to the cluster store.
// It never blocks and coalesces with any already pending sync.
func (m *Machine) requestMachineSync() {
	select {
	case m.syncMachineTrigger <- struct{}{}:
	default:
	}
}

// syncMachineInfo publishes the changing part of the machine profile.
func (m *Machine) syncMachineInfo(ctx context.Context) error {
	info := m.Info(ctx)
	// Retain the last known version if Docker is unavailable.
	if info.DockerVersion == "" {
		old, err := m.store.GetMachine(ctx, info.Id)
		if err != nil {
			return err
		}
		info.DockerVersion = old.DockerVersion
	}
	// The signed assignment already carries the subnet, keys and interface settings.
	info.Network = &pb.NetworkConfig{Endpoints: info.Network.Endpoints}
	return m.store.PublishMachine(ctx, info)
}

// syncDockerContainers watches local Docker containers and syncs them to the cluster store.
func (m *Machine) syncDockerContainers(ctx context.Context) error {
	// Supervise the watch-and-sync pipeline until the context is done.
	boff := backoff.WithContext(backoff.NewExponentialBackOff(
		backoff.WithInitialInterval(100*time.Millisecond),
		backoff.WithMaxInterval(5*time.Second),
		backoff.WithMaxElapsedTime(0),
	), ctx)
	watchAndSync := func() error {
		if wErr := m.dockerService.WatchAndSyncContainers(ctx, m.store, m.requestMachineSync); wErr != nil {
			slog.Error("Failed to watch and sync containers to cluster store, retrying.", "err", wErr)
			return wErr
		}
		return nil
	}
	if err := backoff.Retry(watchAndSync, boff); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("watch and sync containers to cluster store: %w", err)
	}

	return nil
}

// runWireGuard serializes directory updates and endpoint changes.
func (m *Machine) runWireGuard(ctx context.Context, changed <-chan struct{}) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			machines, next, err := m.store.Machines()
			if err != nil {
				return err
			}
			changed = next
			if err := m.configurePeers(machines); err != nil {
				slog.Error("Failed to configure peers.", "err", err)
			}
		case <-ticker.C:
			updated, err := m.wgnet.Refresh()
			if err != nil {
				slog.Error("Failed to refresh WireGuard peers.", "err", err)
			}
			if updated {
				m.savePreferences()
			}
		}
	}
}

func (m *Machine) configurePeers(machines []*pb.MachineInfo) error {
	if len(machines) == 0 {
		return fmt.Errorf("no machines to configure peers")
	}

	cfg := m.state.networkConfig()
	cfg.Peers = make([]network.PeerConfig, 0, len(machines)-1)
	for _, info := range machines {
		// Skip the current machine.
		if info.Id == m.state.ID {
			continue
		}
		if err := info.Network.Validate(); err != nil {
			slog.Error("Invalid machine network configuration.", "machine", info.Name, "err", err)
			continue
		}
		// Ignore errors as they are already validated.
		subnet, _ := info.Network.Subnet.ToPrefix()
		manageIP, _ := info.Network.ManagementIp.ToAddr()
		cfg.Peers = append(cfg.Peers, network.PeerConfig{
			Subnet:       &subnet,
			ManagementIP: manageIP,
			AllEndpoints: endpointsToAddrPorts(info.Network.Endpoints),
			PublicKey:    info.Network.PublicKey,
		})
	}
	if err := m.wgnet.Configure(cfg); err != nil {
		return fmt.Errorf("configure network peers: %w", err)
	}
	m.savePreferences()
	return nil
}

func (m *Machine) savePreferences() {
	if err := m.state.savePreferences(m.wgnet.PreferredEndpoints()); err != nil {
		slog.Error("Failed to save machine state.", "err", err)
	}
}

func (m *Machine) cleanupCluster() error {
	var errs []error
	if err := m.dockerService.Cleanup(); err != nil {
		errs = append(errs, fmt.Errorf("cleanup Docker resources: %w", err))
	}
	if err := m.wgnet.Cleanup(); err != nil {
		errs = append(errs, fmt.Errorf("cleanup WireGuard network: %w", err))
	}
	if err := firewall.CleanupIptablesChains(); err != nil {
		errs = append(errs, fmt.Errorf("cleanup iptables chains: %w", err))
	}

	return errors.Join(errs...)
}
