package operation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stringid"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
)

// PreDeployHookError indicates that a pre-deploy hook container exited with a non-zero code or timed out.
type PreDeployHookError struct {
	error
	ServiceName string
	ContainerID string
	MachineName string
}

func (e *PreDeployHookError) Unwrap() error {
	return e.error
}

// DefaultPreDeployTimeout is the maximum duration to wait for a pre-deploy hook container to complete.
const DefaultPreDeployTimeout = 5 * time.Minute

// preDeployStopTimeout is how long stopping a pre-deploy hook container can take after the timeout or cancellation.
// It exceeds the default Docker stop grace period of 10 seconds before the container is killed.
const preDeployStopTimeout = 30 * time.Second

// RunPreDeployOperation runs a one-shot pre-deploy hook container before service deployment.
type RunPreDeployOperation struct {
	ServiceID string
	Spec      api.ServiceSpec
	MachineID string
	// MachineName is used for formatting the operation as part of the deployment plan.
	MachineName string
}

func (o *RunPreDeployOperation) Execute(ctx context.Context, cluster Client) error {
	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.Spec.Name)
	// Set the event ID override so all downstream client methods (create, start, stop) use the same
	// pre-deploy hook progress event instead of the generic container one.
	ctx = cliprogress.WithEventID(ctx, cliprogress.PreDeployHookEventID(o.Spec.Name, o.MachineName))

	resp, err := cli.CreatePreDeployHookContainer(ctx, o.ServiceID, o.Spec)
	if err != nil {
		return fmt.Errorf("create pre-deploy hook container: %w", err)
	}
	if err = cli.StartContainer(ctx, resp.ID); err != nil {
		return fmt.Errorf("start pre-deploy hook container: %w", err)
	}

	timeout := o.timeout()
	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.PreDeployHookEventID(o.Spec.Name, o.MachineName)
	pw.Event(progress.Waiting(eventID))
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	code, err := cli.WaitForExit(waitCtx, resp.ID)
	if err == nil && code == 0 {
		pw.Event(progress.Event{ID: eventID, Status: progress.Done})
		return nil
	}
	pw.Event(progress.ErrorEvent(eventID))
	name := o.Spec.Name + "/" + stringid.TruncateID(resp.ID)
	reason := fmt.Errorf("failed with exit code: %d", code)
	if err != nil {
		if waitCtx.Err() == nil {
			return fmt.Errorf("wait for pre-deploy hook %s: %w", name, err)
		}
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), preDeployStopTimeout)
		defer stopCancel()
		stopErr := cli.StopContainer(stopCtx, resp.ID, container.StopOptions{})
		if ctx.Err() != nil {
			return fmt.Errorf("pre-deploy hook %s: %w", name, errors.Join(ctx.Err(), stopErr))
		}
		reason = errors.Join(fmt.Errorf("timed out after %s: %w", timeout, waitCtx.Err()), stopErr)
	}
	return &PreDeployHookError{
		ServiceName: o.Spec.Name, ContainerID: resp.ID, MachineName: o.MachineName,
		error: fmt.Errorf("pre-deploy hook container '%s' %w. View logs with 'uc logs %s'", name, reason, o.Spec.Name),
	}
}

func (o *RunPreDeployOperation) timeout() time.Duration {
	if d := o.Spec.PreDeploy.Timeout; d != nil {
		return *d
	}
	return DefaultPreDeployTimeout
}

func (o *RunPreDeployOperation) Format() string {
	cmd := strings.Join(o.Spec.PreDeploy.Command, " ")

	timeout := o.timeout()

	prefix := tui.BoldGreen.Render("▶") + "   " +
		tui.Faint.Render("run pre-deploy hook") + " " +
		o.Spec.Name + " ["
	suffix := "] " +
		tui.Faint.Render("on") + " " +
		o.MachineName + " " +
		tui.Yellow.Render(fmt.Sprintf("(timeout %s)", timeout))

	// Truncate the command to fit within the terminal width.
	termWidth := tui.TerminalWidth()
	if termWidth > 0 {
		buffer := 10
		maxCmdWidth := termWidth - lipgloss.Width(prefix) - lipgloss.Width(suffix) - buffer
		if maxCmdWidth <= 0 {
			maxCmdWidth = 10
		}
		cmd = ansi.Truncate(cmd, maxCmdWidth, "…")
	}

	return prefix + cmd + suffix
}
