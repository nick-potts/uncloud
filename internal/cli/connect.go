package cli

import (
	"cmp"
	"context"
	"fmt"
	"os"

	"github.com/psviderski/uncloud/internal/cli/config"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/internal/fs"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/psviderski/uncloud/pkg/client/connector"
)

// ConnectOptions configures the behavior of cluster connection attempts.
type ConnectOptions struct {
	// Whether to show connection progress spinner if stdout is a terminal or progress logs if not.
	ShowProgress bool
}

func ConnectCluster(ctx context.Context, conn config.MachineConnection, opts ConnectOptions) (*client.Client, error) {
	if !opts.ShowProgress {
		return connectCluster(ctx, conn)
	}
	var c *client.Client
	err := tui.RunSpinner(ctx, "Connecting to "+conn.String(), func(ctx context.Context) error {
		var err error
		c, err = connectCluster(ctx, conn)
		return err
	})
	if !tui.IsTerminalAvailable() {
		if err != nil {
			fmt.Fprintln(os.Stderr, "Connection failed:", err)
		} else {
			fmt.Fprintln(os.Stderr, "Connected to cluster.")
		}
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

func connectCluster(ctx context.Context, conn config.MachineConnection) (*client.Client, error) {
	if err := conn.Validate(); err != nil {
		return nil, fmt.Errorf("invalid connection configuration: %w", err)
	}

	if conn.TCP != nil && conn.TCP.IsValid() {
		return connector.TCP(*conn.TCP)
	}
	if conn.Unix != "" {
		return connector.Unix(conn.Unix)
	}

	sshDest := cmp.Or(conn.SSH, conn.SSHCLI, conn.SSHGo)
	user, host, port, err := sshDest.Parse()
	if err != nil {
		return nil, fmt.Errorf("parse SSH connection %q: %w", sshDest, err)
	}

	keyPath := fs.ExpandHomeDir(conn.SSHKeyFile)

	sshConfig := connector.SSHConnectorConfig{
		User:    user,
		Host:    host,
		Port:    port,
		KeyPath: keyPath,
	}

	return connector.OpenSSH(ctx, sshConfig)
}
