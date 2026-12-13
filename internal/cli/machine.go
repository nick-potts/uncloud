package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/psviderski/uncloud/internal/cli/config"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/client/connector"
)

type RemoteMachine struct {
	connector.SSHConnectorConfig
}

func ParseRemoteMachine(destination, key string) (*RemoteMachine, error) {
	user, host, port, err := config.SSHAddress(destination).Parse()
	if err != nil {
		return nil, fmt.Errorf("parse remote machine: %w", err)
	}
	return &RemoteMachine{connector.SSHConnectorConfig{User: user, Host: host, Port: port, KeyPath: key}}, nil
}

// Run the entire install in one SSH session. Resolve the login on the host since SSH config can select it.
const installKit = `set -e
if [ "$(id -u)" != 0 ]; then
    set -- sudo UNCLOUD_GROUP_ADD_USER="$(id -un)"
else
    set --
fi
exec "$@" bash -ec '
dir=$(mktemp -d)
cleanup() { rm -rf -- "$dir"; }
trap cleanup EXIT
cd "$dir"
tar -xf -
bash install.sh'`

func provisionMachine(ctx context.Context, remote *RemoteMachine) error {
	uc, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate uc kit: %w", err)
	}
	archive := exec.CommandContext(ctx, "tar", "-C", filepath.Dir(uc), "-cf", "-",
		"uncloudd", "post", "uninstall.sh", "SHA256SUMS", "install.sh")
	archive.Stderr = os.Stderr
	input, err := archive.StdoutPipe()
	if err != nil {
		return err
	}
	if err := archive.Start(); err != nil {
		return fmt.Errorf("pack uc kit: %w", err)
	}

	args := remote.Args([]string{"-S", "none"})
	install := exec.CommandContext(ctx, "ssh", append(args, installKit)...)
	install.Stdin, install.Stdout, install.Stderr = input, os.Stdout, os.Stderr
	install.Cancel = func() error { return install.Process.Signal(os.Interrupt) }
	install.WaitDelay = 5 * time.Second
	err = install.Run()
	_ = input.Close()
	packErr := archive.Wait()
	if err != nil {
		return fmt.Errorf("install uc kit (requires root or passwordless sudo): %w", err)
	}
	if packErr != nil {
		return fmt.Errorf("pack uc kit: %w", packErr)
	}
	return nil
}

func promptResetMachine(ctx context.Context) error {
	if !tui.IsTerminalAvailable() {
		return errors.New("the remote machine is already initialised as a cluster member; " +
			"cannot ask to confirm reset in non-interactive mode, " +
			"use --yes flag or set UNCLOUD_AUTO_CONFIRM=true to auto-confirm")
	}

	fmt.Fprintln(os.Stderr,
		tui.Red.Render("The remote machine is already initialised as a cluster member. Resetting it will:\n"+
			"- Remove all service containers from the machine\n"+
			"- Reset the Uncloud daemon on the machine to the uninitialised state"))

	confirmed, err := tui.ConfirmDanger(ctx, "Do you want to reset it first?")
	if err != nil {
		return fmt.Errorf("prompt user to confirm: %w", err)
	}

	if !confirmed {
		return fmt.Errorf("remote machine is already initialised as a cluster member")
	}

	return nil
}
