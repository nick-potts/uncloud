package connector

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/docker/cli/cli/connhelper/commandconn"
	"github.com/psviderski/uncloud/pkg/client"
	"google.golang.org/grpc"
)

// controlSocketPath returns a unique control socket path for the SSH connection.
// Returns an empty string if unable to find or create a suitable path.
func controlSocketPath() string {
	// %C is expanded by `ssh` to a hash of user, local and remote hostnames, port, and the contents
	// of the ProxyJump option. This ensures that shared connections are uniquely identified.
	sockName := "uc_control_%C.sock"

	// Prefer XDG_RUNTIME_DIR if set and the directory exists, fall back to ~/.ssh if it exists.
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		// On WSL2 without systemd, XDG_RUNTIME_DIR may be set to /run/user/$UID that doesn't actually exist,
		// so existence must be verified before use: https://github.com/psviderski/uncloud/issues/319.
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return filepath.Join(dir, sockName)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		sshDir := filepath.Join(home, ".ssh")
		if fi, sErr := os.Stat(sshDir); sErr == nil && fi.IsDir() {
			return filepath.Join(sshDir, sockName)
		}
	}

	// Last resort: create a subdirectory in temp with restricted permissions.
	tmpDir := filepath.Join(os.TempDir(), fmt.Sprintf("uncloud-%d", os.Getuid()))
	path := filepath.Join(tmpDir, sockName)
	if len(path)-2+40 < 104 { // 40 chars for %C hash, 104 is typical UNIX socket path limit
		if err := os.MkdirAll(tmpDir, 0o700); err == nil {
			return path
		}
	}

	return ""
}

// OpenSSH checks login before selecting a configured connection and reuses it for subsequent calls.
func OpenSSH(ctx context.Context, cfg SSHConnectorConfig) (*client.Client, error) {
	args := cfg.buildSSHArgs(controlSocketPath())
	probe := exec.CommandContext(ctx, "ssh", append(args, "true")...)
	if output, err := probe.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("SSH connection to '%s': %w: %s", cfg.Destination(), err, strings.TrimSpace(string(output)))
	}
	return cfg.open(args)
}

// FreshSSH starts a new login so newly granted group membership takes effect.
func FreshSSH(cfg SSHConnectorConfig) (*client.Client, error) {
	return cfg.open(cfg.buildSSHArgs(""))
}

func (cfg SSHConnectorConfig) open(args []string) (*client.Client, error) {
	args = append(args, "uncloudd", "dial-stdio")
	if cfg.SockPath != "" {
		args = append(args, "--socket", cfg.SockPath)
	}
	return dial("passthrough:///", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		conn, err := commandconn.New(ctx, "ssh", args...)
		if err != nil {
			return nil, fmt.Errorf("SSH connection to '%s': %w", cfg.Destination(), err)
		}
		return conn, nil
	}))
}

func (cfg SSHConnectorConfig) buildSSHArgs(controlPath string) []string {
	if controlPath == "" {
		return cfg.Args([]string{"-S", "none"})
	}
	persist := cmp.Or(os.Getenv("UNCLOUD_SSH_CONTROL_PERSIST"), "10m")
	return cfg.Args([]string{"-o", "ControlMaster=auto", "-o", "ControlPath=" + controlPath, "-o", "ControlPersist=" + persist})
}

// Args appends the non-interactive SSH options and destination after any caller options.
func (cfg SSHConnectorConfig) Args(args []string) []string {
	args = append(args, "-o", "ConnectTimeout=5", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-T")
	if cfg.Port != 0 {
		args = append(args, "-p", strconv.Itoa(cfg.Port))
	}
	if cfg.KeyPath != "" {
		args = append(args, "-i", cfg.KeyPath)
	}
	return append(args, cfg.Destination())
}
