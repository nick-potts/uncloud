package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"

	"github.com/moby/term"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// ExecConfig contains options for executing a command in a container.
type ExecConfig struct {
	// Container ID to execute the command in.
	ContainerID string
	// Exec configuration.
	Options api.ExecOptions
}

// A read can return both data and EOF. Send the data before closing stdin.
type stdinRead struct {
	data []byte
	err  error
}

// A caller-supplied reader can block past the end of the command. Only the
// reader goroutine waits on Read, and it never owns the gRPC stream.
func readStdin(ctx context.Context, stdin io.Reader, reads chan<- stdinRead) {
	buf := make([]byte, 32*1024)
	for {
		n, err := stdin.Read(buf)
		select {
		case <-ctx.Done():
			return
		case reads <- stdinRead{bytes.Clone(buf[:n]), err}:
		}
		if err != nil {
			return
		}
	}
}

// Serialize resize events and stdin with CloseSend.
func sendExecInput(ctx context.Context, stream pb.Docker_ExecContainerClient, stdin io.Reader, resize <-chan os.Signal) error {
	defer stream.CloseSend()

	reads := make(chan stdinRead)
	go readStdin(ctx, stdin, reads)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-resize:
			sendWindowSize(stream)
		case read := <-reads:
			if len(read.data) > 0 {
				if err := stream.Send(&pb.ExecContainerRequest{
					Payload: &pb.ExecContainerRequest_Stdin{Stdin: read.data},
				}); err != nil {
					if ctx.Err() != nil {
						return nil
					}
					return fmt.Errorf("send stdin: %w", err)
				}
			}
			if read.err == io.EOF {
				return nil
			}
			if read.err != nil {
				return fmt.Errorf("read stdin: %w", read.err)
			}
		}
	}
}

func sendWindowSize(stream pb.Docker_ExecContainerClient) {
	size, err := term.GetWinsize(os.Stdin.Fd())
	if err != nil {
		slog.Debug("get window size", "error", err)
		return
	}
	err = stream.Send(&pb.ExecContainerRequest{
		Payload: &pb.ExecContainerRequest_Resize{Resize: &pb.ResizeEvent{
			Height: uint32(size.Height),
			Width:  uint32(size.Width),
		}},
	})
	if err != nil {
		slog.Debug("send resize request", "error", err)
	}
}

func receiveExecOutput(stream pb.Docker_ExecContainerClient, stdout, stderr io.Writer, detach bool) (int, error) {
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			if detach {
				return 0, nil
			}
			return 1, nil
		}
		if err != nil {
			return 1, fmt.Errorf("receive from stream: %w", err)
		}

		switch payload := resp.Payload.(type) {
		case *pb.ExecContainerResponse_Stdout:
			if _, err := stdout.Write(payload.Stdout); err != nil {
				return 1, fmt.Errorf("write stdout: %w", err)
			}
		case *pb.ExecContainerResponse_Stderr:
			if _, err := stderr.Write(payload.Stderr); err != nil {
				return 1, fmt.Errorf("write stderr: %w", err)
			}
		case *pb.ExecContainerResponse_ExitCode:
			return int(payload.ExitCode), nil
		}
	}
}

// ExecContainer executes a command in a running container with bidirectional streaming.
// TODO: This can be merged with pkg/client as it's an unnecessary logic split.
func (c *Client) ExecContainer(ctx context.Context, opts ExecConfig) (exitCode int, err error) {
	// Note: In non-interactive mode (without TTY), signals like SIGTERM/SIGINT cancel ctx by the uc CLI, which
	// ends the exec stream without forwarding the signals to the remote container process. We could forward these
	// signals (useful for long-running commands), but for example "kubectl exec" doesn't do this either (as of
	// November 2025), so we keep it simple for now.

	slog.Debug("starting ExecContainer", "containerID", opts.ContainerID, "options", opts.Options)

	stdin, stdout, stderr := opts.Options.Stdin, opts.Options.Stdout, opts.Options.Stderr
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}

	// Marshal the exec config
	configBytes, err := json.Marshal(opts.Options)
	if err != nil {
		return -1, fmt.Errorf("marshal exec config: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	stream, err := c.GRPCClient.ExecContainer(ctx)
	if err != nil {
		return -1, fmt.Errorf("create exec stream: %w", err)
	}

	// Send the initial configuration
	if err := stream.Send(&pb.ExecContainerRequest{
		Payload: &pb.ExecContainerRequest_Config{
			Config: &pb.ExecConfig{
				ContainerId: opts.ContainerID,
				Options:     configBytes,
			},
		},
	}); err != nil {
		return -1, fmt.Errorf("send exec config: %w", err)
	}

	// Receive the exec ID
	resp, err := stream.Recv()
	if err != nil {
		return -1, fmt.Errorf("receive exec ID: %w", err)
	}
	if resp.GetExecId() == "" {
		return -1, fmt.Errorf("expected exec ID in first response")
	}

	var resize chan os.Signal
	if opts.Options.AttachStdin && opts.Options.Tty {
		fd, ok := term.GetFdInfo(os.Stdin)
		if !ok {
			return -1, fmt.Errorf("setup terminal: stdin is not a terminal")
		}
		state, err := term.SetRawTerminal(fd)
		if err != nil {
			return -1, fmt.Errorf("setup terminal: set raw terminal: %w", err)
		}
		defer term.RestoreTerminal(fd, state)

		resize = make(chan os.Signal, 1)
		signal.Notify(resize, unix.SIGWINCH)
		defer signal.Stop(resize)
		sendWindowSize(stream)
	}

	if opts.Options.AttachStdin {
		group.Go(func() error {
			return sendExecInput(ctx, stream, stdin, resize)
		})
	} else {
		stream.CloseSend()
	}

	exitCode, err = receiveExecOutput(stream, stdout, stderr, opts.Options.Detach)
	cancel()
	if inputErr := group.Wait(); inputErr != nil {
		return 1, inputErr
	}
	return exitCode, err
}
