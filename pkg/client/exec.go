package client

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/moby/term"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sys/unix"
)

func (c *machineConn) exec(ctx context.Context, id string, opts api.ExecOptions) (int, error) {
	exec, err := c.engine.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          opts.Command,
		AttachStdin:  opts.AttachStdin,
		AttachStdout: opts.AttachStdout,
		AttachStderr: opts.AttachStderr,
		Tty:          opts.Tty,
		User:         opts.User,
		Privileged:   opts.Privileged,
		WorkingDir:   opts.WorkingDir,
		Env:          opts.Env,
	})
	if err != nil {
		return 1, err
	}
	if opts.Detach {
		if err := c.engine.ContainerExecStart(ctx, exec.ID, container.ExecStartOptions{Tty: opts.Tty, Detach: true}); err != nil {
			return 1, err
		}
		return 0, nil
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	attach := container.ExecAttachOptions{Tty: opts.Tty}
	if opts.Tty && opts.AttachStdin {
		fd, ok := term.GetFdInfo(os.Stdin)
		if !ok {
			return -1, fmt.Errorf("stdin is not a terminal")
		}
		state, err := term.SetRawTerminal(fd)
		if err != nil {
			return -1, fmt.Errorf("set raw terminal: %w", err)
		}
		defer term.RestoreTerminal(fd, state)

		// A resize sent before attach can arrive before Docker creates the terminal.
		if size, err := term.GetWinsize(fd); err == nil {
			attach.ConsoleSize = &[2]uint{uint(size.Height), uint(size.Width)}
		}
		go c.resizeExec(ctx, exec.ID, fd)
	}

	stream, err := c.engine.ContainerExecAttach(ctx, exec.ID, attach)
	if err != nil {
		return 1, err
	}
	defer stream.Close()
	defer context.AfterFunc(ctx, stream.Close)()

	if opts.AttachStdin {
		go func() {
			if _, err := io.Copy(stream.Conn, cmp.Or[io.Reader](opts.Stdin, os.Stdin)); err != nil {
				cancel(fmt.Errorf("send stdin: %w", err))
			}
			// Piped commands may wait for EOF before writing their reply. Closing a TTY detaches it.
			if !opts.Tty {
				stream.CloseWrite()
			}
		}()
	} else {
		stream.CloseWrite()
	}

	stdout := cmp.Or[io.Writer](opts.Stdout, os.Stdout)
	if opts.Tty {
		_, err = io.Copy(stdout, stream.Reader)
	} else {
		_, err = stdcopy.StdCopy(stdout, cmp.Or[io.Writer](opts.Stderr, os.Stderr), stream.Reader)
	}
	if cause := context.Cause(ctx); cause != nil {
		return 1, cause
	}
	if err != nil {
		return 1, err
	}
	// A machine shutting down looks like normal EOF. Only bound the final status lookup.
	statusCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	result, err := c.engine.ContainerExecInspect(statusCtx, exec.ID)
	if err != nil {
		return 1, fmt.Errorf("get exec exit code: %w", err)
	}
	return result.ExitCode, nil
}

func (c *machineConn) resizeExec(ctx context.Context, id string, fd uintptr) {
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, unix.SIGWINCH)
	defer signal.Stop(resize)
	for {
		select {
		case <-ctx.Done():
			return
		case <-resize:
			if size, err := term.GetWinsize(fd); err == nil {
				_ = c.engine.ContainerExecResize(ctx, id, container.ResizeOptions{
					Height: uint(size.Height),
					Width:  uint(size.Width),
				})
			}
		}
	}
}
