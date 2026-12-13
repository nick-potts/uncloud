package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"

	"github.com/psviderski/uncloud/internal/machine"
	"github.com/spf13/cobra"
)

func newDialStdioCommand() *cobra.Command {
	var socketPath string

	cmd := &cobra.Command{
		Use:    "dial-stdio",
		Short:  "Proxy stdin/stdout to the Uncloud API socket",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDialStdio(cmd.Context(), socketPath)
		},
	}

	cmd.Flags().StringVar(&socketPath, "socket", machine.DefaultClusterAPISockPath,
		"Path to the Uncloud API socket")

	return cmd
}

func runDialStdio(ctx context.Context, socketPath string) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("connect to socket %q: %w", socketPath, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// Signal EOF to the daemon after the last request byte, then drain its reply.
	// If the daemon finishes first, exit even if the SSH client still has stdin open.
	done := make(chan error, 2)
	go func() {
		if _, err := io.Copy(conn, os.Stdin); err != nil {
			done <- err
			return
		}
		if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
			done <- err
		}
	}()
	go func() {
		_, err := io.Copy(os.Stdout, conn)
		done <- err
	}()
	return <-done
}
