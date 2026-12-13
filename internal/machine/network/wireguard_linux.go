//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type WireGuardNetwork struct {
	link  netlink.Link
	peers map[wgtypes.Key]peer
	// running indicates whether the network control loop (Run) is currently running.
	running bool
	// mu synchronises concurrent network configuration changes.
	mu sync.Mutex
}

func NewWireGuardNetwork() (*WireGuardNetwork, error) {
	link, err := createOrGetLink(WireGuardInterfaceName)
	if err != nil {
		return nil, fmt.Errorf("create or get WireGuard link %q: %v", WireGuardInterfaceName, err)
	}
	return &WireGuardNetwork{link: link}, nil
}

// createOrGetLink creates a new WireGuard link with the given name if it doesn't already exist, otherwise it returns the existing link.
func createOrGetLink(name string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	if err == nil {
		slog.Info("Found existing WireGuard interface.", "name", name)
		return link, nil
	}
	//goland:noinspection GoTypeAssertionOnErrors
	if _, ok := err.(netlink.LinkNotFoundError); !ok {
		return nil, fmt.Errorf("find WireGuard link %q: %v", name, err)
	}
	link = &netlink.GenericLink{
		LinkAttrs: netlink.LinkAttrs{Name: name},
		LinkType:  "wireguard",
	}
	if err = netlink.LinkAdd(link); err != nil {
		return nil, fmt.Errorf("create WireGuard link %q: %v", name, err)
	}
	slog.Info("Created WireGuard interface.", "name", name)

	// Refetch the link to get the most up-to-date information.
	link, err = netlink.LinkByName(name)
	if err != nil {
		return nil, fmt.Errorf("find created WireGuard link %q: %v", name, err)
	}
	return link, nil
}

// Configure applies the given configuration to the WireGuard network interface.
// It updates device and peers settings, subnet, and peer routes.
func (n *WireGuardNetwork) Configure(config Config, peers []PeerConfig) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if err := n.configureDevice(config, peers); err != nil {
		return err
	}
	slog.Info("Configured WireGuard interface.", "name", n.link.Attrs().Name, "peers", len(n.peers))

	if err := n.updateAddress(config.ManagementIP); err != nil {
		return err
	}

	// Set the MTU on the WireGuard interface if it differs from the configured value.
	if mtu := config.EffectiveMTU(); n.link.Attrs().MTU != mtu {
		if err := netlink.LinkSetMTU(n.link, mtu); err != nil {
			return fmt.Errorf("set MTU %d on WireGuard link %q: %w", mtu, n.link.Attrs().Name, err)
		}
		slog.Info("Set MTU on the WireGuard interface.", "name", n.link.Attrs().Name, "mtu", mtu)
	}

	// Bring the WireGuard interface up if it's not already up.
	if n.link.Attrs().Flags&unix.IFF_UP != unix.IFF_UP {
		if err := netlink.LinkSetUp(n.link); err != nil {
			return fmt.Errorf("set WireGuard link %q up: %w", n.link.Attrs().Name, err)
		}
		slog.Info("Brought WireGuard interface up.", "name", n.link.Attrs().Name)
	}
	return n.updatePeerRoutes(MachineIP(config.Subnet), peers)
}

func (n *WireGuardNetwork) configureDevice(config Config, peers []PeerConfig) error {
	wg, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("create WireGuard client: %w", err)
	}
	defer wg.Close()
	name := n.link.Attrs().Name
	dev, err := wg.Device(name)
	if err != nil {
		return fmt.Errorf("get WireGuard device %q: %w", name, err)
	}
	key, err := wgtypes.NewKey(config.PrivateKey)
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}
	port := config.EffectiveWireGuardPort()
	cfg := wgtypes.Config{PrivateKey: &key, ListenPort: &port}

	live := make(map[wgtypes.Key]wgtypes.Peer, len(dev.Peers))
	for _, p := range dev.Peers {
		live[p.PublicKey] = p
	}
	next := make(map[wgtypes.Key]peer, len(peers))
	keepalive := WireGuardKeepaliveInterval
	now := time.Now()
	for _, pc := range peers {
		key, err := wgtypes.NewKey(pc.PublicKey)
		if err != nil {
			return fmt.Errorf("parse public key: %w", err)
		}
		update := wgtypes.PeerConfig{
			PublicKey:                   key,
			ReplaceAllowedIPs:           true,
			AllowedIPs:                  pc.allowedIPs(),
			PersistentKeepaliveInterval: &keepalive,
		}
		p := peer{endpoints: pc.Endpoints, triedAt: n.peers[key].triedAt}
		// Leaving Endpoint unset preserves the device's working path across daemon restarts.
		if endpoint := p.nextEndpoint(live[key], now); endpoint.IsValid() {
			update.Endpoint = net.UDPAddrFromAddrPort(endpoint)
			p.triedAt = now
		}
		next[key] = p
		cfg.Peers = append(cfg.Peers, update)
		delete(live, key)
	}
	for key := range live {
		cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: key, Remove: true})
	}
	if err := wg.ConfigureDevice(name, cfg); err != nil {
		return fmt.Errorf("configure WireGuard device %q: %w", name, err)
	}
	n.peers = next
	return nil
}

func (n *WireGuardNetwork) updateAddress(ip netip.Addr) error {
	addr := hostNetwork(ip)
	if err := netlink.AddrAdd(n.link, &netlink.Addr{IPNet: &addr}); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("add management address %s: %w", ip, err)
	}
	addrs, err := netlink.AddrList(n.link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("list WireGuard addresses: %w", err)
	}
	for _, a := range addrs {
		if a.IPNet.String() == addr.String() {
			continue
		}
		if err := netlink.AddrDel(n.link, &a); err != nil {
			return fmt.Errorf("remove address %s: %w", a, err)
		}
	}
	return nil
}

// Install the allowed IPs directly. At two routes per machine, combining
// adjacent subnets saves little and makes removing one peer more complicated.
func (n *WireGuardNetwork) updatePeerRoutes(machineIP netip.Addr, peers []PeerConfig) error {
	wanted := make(map[string]bool, len(peers)*2)
	for _, p := range peers {
		for _, dst := range p.allowedIPs() {
			route := netlink.Route{LinkIndex: n.link.Attrs().Index, Scope: netlink.SCOPE_LINK, Dst: &dst}
			if dst.IP.To4() != nil {
				route.Src = machineIP.AsSlice()
			}
			if err := netlink.RouteAdd(&route); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("add peer route %s: %w", dst.String(), err)
			}
			wanted[dst.String()] = true
		}
	}
	routes, err := netlink.RouteList(n.link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("list peer routes: %w", err)
	}
	for _, route := range routes {
		if wanted[route.Dst.String()] {
			continue
		}
		if err := netlink.RouteDel(&route); err != nil {
			return fmt.Errorf("remove peer route %s: %w", route.Dst, err)
		}
	}
	return nil
}

func (n *WireGuardNetwork) Run(ctx context.Context) error {
	wg, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("create WireGuard client: %w", err)
	}
	defer wg.Close()

	n.mu.Lock()
	if n.running {
		n.mu.Unlock()
		return errors.New("network is already running")
	}
	n.running = true
	n.mu.Unlock()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			n.mu.Lock()
			err := n.rotateEndpoints(wg)
			n.mu.Unlock()
			if err != nil {
				slog.Error("Rotate WireGuard endpoints.", "err", err)
			}
		case <-ctx.Done():
			n.mu.Lock()
			n.running = false
			n.mu.Unlock()
			return nil
		}
	}
}

// The device owns the current endpoint and handshake time. Only the time
// of our last attempt is local to this process.
func (n *WireGuardNetwork) rotateEndpoints(wg *wgctrl.Client) error {
	name := n.link.Attrs().Name
	dev, err := wg.Device(name)
	if err != nil {
		return err
	}
	now := time.Now()
	var patch wgtypes.Config
	for _, live := range dev.Peers {
		next := n.peers[live.PublicKey].nextEndpoint(live, now)
		if !next.IsValid() {
			continue
		}
		patch.Peers = append(patch.Peers, wgtypes.PeerConfig{
			PublicKey:  live.PublicKey,
			UpdateOnly: true,
			Endpoint:   net.UDPAddrFromAddrPort(next),
		})
	}
	if len(patch.Peers) == 0 {
		return nil
	}
	if err := wg.ConfigureDevice(name, patch); err != nil {
		return err
	}
	for _, change := range patch.Peers {
		p := n.peers[change.PublicKey]
		p.triedAt = now
		n.peers[change.PublicKey] = p
		slog.Info("Changed peer endpoint.", "public_key", change.PublicKey, "endpoint", change.Endpoint)
	}
	return nil
}

// Cleanup deletes the WireGuard link. The network must not be running when this method is called.
func (n *WireGuardNetwork) Cleanup() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.running {
		return errors.New("network is still running, stop it before cleanup")
	}

	// Delete the WireGuard link.
	name := n.link.Attrs().Name
	if err := netlink.LinkDel(n.link); err != nil {
		return fmt.Errorf("delete WireGuard link %q: %w", name, err)
	}
	n.link = nil
	slog.Info("Deleted WireGuard interface.", "name", name)

	return nil
}
