package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/cli/completion"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/spf13/cobra"
)

// NewProxyCommand creates a new command to proxy a local port to a service's port in the cluster.
func NewProxyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "proxy SERVICE [LOCAL_PORT:]REMOTE_PORT",
		Args:  cobra.ExactArgs(2),
		Short: "Proxy a service port to a local port.",
		Long: `Proxy a service port in the cluster to a local port on this machine.

If the service runs multiple containers, the command connects to the first running and healthy one.
If you don't provide a local port, the command picks a random one.

The connection stays open for as long as the command runs.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)

			var localPort int
			parts := strings.Split(args[1], ":")
			if len(parts) > 2 {
				return fmt.Errorf("invalid port")
			}
			if len(parts) == 2 {
				local, err := strconv.Atoi(parts[0])
				if err != nil {
					return fmt.Errorf("invalid local port: '%s': %w", parts[0], err)
				}
				localPort = local
			}
			remote := parts[len(parts)-1]
			port, err := strconv.Atoi(remote)
			if err != nil {
				return fmt.Errorf("invalid remote port: '%s': %w", remote, err)
			}
			return runProxy(cmd.Context(), uncli, args[0], localPort, port)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return completion.Services(cmd.Context(), uncli, args, toComplete)
		},
	}

	return cmd
}

func runProxy(ctx context.Context, uncli *cli.CLI, service string, localPort, remotePort int) error {
	if localPort < 0 || localPort > 65535 {
		return fmt.Errorf("invalid local port %d: must be between 0 and 65535", localPort)
	}
	if remotePort < 1 || remotePort > 65535 {
		return fmt.Errorf("invalid remote port %d: must be between 1 and 65535", remotePort)
	}

	clusterClient, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer clusterClient.Close()

	svc, err := clusterClient.InspectService(ctx, service)
	if err != nil {
		if errors.Is(err, api.ErrNotFound) {
			return fmt.Errorf("service '%s' not found in the cluster", service)
		}
		return fmt.Errorf("inspect service '%s': %w", service, err)
	}

	// Pick the first running and healthy container to proxy to.
	var ctr *api.MachineServiceContainer
	for i := range svc.Containers {
		if svc.Containers[i].Container.Healthy() {
			ctr = &svc.Containers[i]
			break
		}
	}
	if ctr == nil {
		return fmt.Errorf("no running healthy container found for service '%s'", service)
	}

	containerID := ctr.Container.ShortID()
	ip := ctr.Container.UncloudNetworkIP()
	if !ip.IsPrivate() {
		return fmt.Errorf("container '%s' has no private address on the uncloud Docker network",
			containerID)
	}

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort})
	if err != nil {
		return fmt.Errorf("listen on 127.0.0.1:%d: %w", localPort, err)
	}
	defer listener.Close()
	remoteAddr := net.JoinHostPort(ip.String(), strconv.Itoa(remotePort))

	// Prefix the local address with the scheme for common HTTP ports so it becomes control-clickable in most
	// terminals. We assume plain HTTP since TLS is typically terminated by Caddy in front of the service.
	fmt.Printf("%s%s → %s (%s%s%s)\n", schemeForPort(remotePort), listener.Addr(),
		remoteAddr, service, tui.Faint.Render("/"), containerID)

	var active sync.WaitGroup
	defer active.Wait()
	ctx, cancel := context.WithCancel(client.MachineContext(ctx, ctr.MachineID))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()

	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept local connection: %w", err)
		}
		active.Go(func() {
			defer conn.Close()
			err := clusterClient.Docker.ProxyServicePort(ctx, ctr.Container.ID, uint16(remotePort), conn)
			if err != nil && ctx.Err() == nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				fmt.Printf("Failed to proxy a connection to '%s': %v\n", remoteAddr, err)
			}
		})
	}
}

// schemeForPort returns the "http://" URL scheme prefix for the ports most likely to serve plain HTTP,
// or an empty string otherwise.
func schemeForPort(port int) string {
	switch port {
	case 80, 3000, 8000, 8080, 8081, 8888, 9090:
		return "http://"
	default:
		return ""
	}
}
