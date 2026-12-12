package operation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stringid"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
)

// ContainerHealthError indicates that a service container failed to become healthy during deployment.
type ContainerHealthError struct {
	error
	ServiceName string
	ContainerID string
	MachineName string
}

func (e *ContainerHealthError) Unwrap() error {
	return e.error
}

// RunContainerOperation starts a new or previously created container on a specific machine.
type RunContainerOperation struct {
	ServiceID   string
	Spec        api.ServiceSpec
	MachineID   string
	MachineName string
	// CreatedID is set when resuming a container created by an interrupted deployment.
	CreatedID string
	// Replaces is the old container to remove after a successful start.
	Replaces *api.ServiceContainer
	// Order specifies whether to stop the old container before or after starting the new one.
	Order             string
	SkipHealthMonitor bool
	// Later removals can refer to Result before Docker assigns the new container ID.
	Result Backend
}

func (o *RunContainerOperation) Execute(ctx context.Context, cluster Client) error {
	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.Spec.Name)
	old := o.Replaces
	label := "container"
	if old != nil {
		label = "new container"
	}

	// CreateContainer also pulls the image. Finish the pull before stopping the old container.
	containerID := o.CreatedID
	startCtx := ctx
	if containerID == "" {
		resp, err := cli.CreateContainer(ctx, o.ServiceID, o.Spec)
		if err != nil {
			return fmt.Errorf("create %s: %w", label, err)
		}
		containerID = resp.ID
		eventID := cliprogress.NewContainerEventID(ctx, resp.Name, o.MachineName)
		startCtx = cliprogress.WithEventID(ctx, eventID)
	}

	stopFirst := old != nil && o.Order == api.UpdateOrderStopFirst
	stoppedOld := false
	if stopFirst {
		current, err := cli.InspectContainer(ctx, old.ID)
		if err != nil {
			return fmt.Errorf("inspect old container: %w", err)
		}
		if current.Container.State.Running {
			if err := cli.StopContainer(ctx, old.ID, stopOptions(o.Spec.Container.StopGracePeriod)); err != nil {
				return fmt.Errorf("stop old container: %w", err)
			}
			stoppedOld = true
		}
	}

	if err := cli.StartContainer(startCtx, containerID); err != nil {
		return fmt.Errorf("start %s: %w", label, err)
	}
	if !o.SkipHealthMonitor {
		opts := api.WaitContainerHealthyOptions{MonitorPeriod: o.Spec.UpdateConfig.MonitorPeriod}
		if err := cli.WaitContainerHealthy(startCtx, containerID, opts); err != nil {
			return o.handleHealthFailure(ctx, cli, containerID, label, stoppedOld, err)
		}
	}

	o.Result.MachineID = o.MachineID
	o.Result.MachineName = o.MachineName
	o.Result.ID = containerID
	o.Result.Spec = o.Spec
	if old == nil {
		return nil
	}

	if !stopFirst && old.Healthy() {
		if err := o.Result.verifyIngress(ctx, cluster, cli, *old); err != nil {
			return fmt.Errorf("keeping old container %s: %w", old.ID, err)
		}
	}
	if !stopFirst {
		if err := cli.StopContainer(ctx, old.ID, stopOptions(o.Spec.Container.StopGracePeriod)); err != nil {
			return fmt.Errorf("stop old container: %w", err)
		}
	}
	if err := cli.RemoveContainer(ctx, old.ID, container.RemoveOptions{RemoveVolumes: true}); err != nil {
		return fmt.Errorf("remove old container: %w", err)
	}
	return nil
}

func (o *RunContainerOperation) handleHealthFailure(
	ctx context.Context, cli api.ContainerOperations, containerID, label string, stoppedOld bool, cause error,
) error {
	name := o.Spec.Name + "/" + stringid.TruncateID(containerID)
	if ctx.Err() != nil {
		// Leave the interrupted container running so the next deployment can resume it.
		return fmt.Errorf("wait for %s '%s' to become healthy: %w", label, name, ctx.Err())
	}

	failure := fmt.Errorf("%s '%s' failed to become healthy: %w", label, name, cause)
	if o.Replaces != nil {
		// Keep the failed container for inspection without overwriting its Unhealthy progress line.
		quietCtx := progress.WithContextWriter(ctx, nil)
		_ = cli.StopContainer(quietCtx, containerID, stopOptions(o.Spec.Container.StopGracePeriod))
		failure = fmt.Errorf("%w. It's stopped and available for inspection. View logs with 'uc logs %s'", failure, name)
	}

	if stoppedOld {
		old := o.Replaces
		oldName := old.ServiceSpec.Name + "/" + old.ShortID()
		if err := cli.StartContainer(ctx, old.ID); err != nil {
			failure = fmt.Errorf("%w. Rolled back to old container '%s' but failed to restart it: %w", failure, oldName, err)
		} else {
			failure = fmt.Errorf("%w. Rolled back to old container '%s'", failure, oldName)
		}
	}

	return &ContainerHealthError{
		error:       failure,
		ServiceName: o.Spec.Name,
		ContainerID: containerID,
		MachineName: o.MachineName,
	}
}

func (o *RunContainerOperation) Format() string {
	if o.CreatedID != "" {
		return fmt.Sprintf("resume %s/%s on %s", o.Spec.Name, stringid.TruncateID(o.CreatedID), o.MachineName)
	}
	if o.Replaces == nil {
		return tui.BoldGreen.Render("+") + "   " +
			tui.Faint.Render("run container") + " " + o.Spec.Name + " " +
			tui.Faint.Render("on") + " " + o.MachineName
	}
	displayName := o.Spec.Name + tui.Faint.Render("/") + o.Replaces.ShortID()

	if o.Order == api.UpdateOrderStopFirst {
		return tui.BoldYellow.Render("-") + tui.Yellow.Render("/") + tui.BoldYellow.Render("+") + " " +
			tui.Faint.Render("replace container") + " " +
			displayName + " " +
			tui.Faint.Render("on") + " " +
			o.MachineName + " " +
			tui.Yellow.Render("(stop-first)")
	}
	return tui.BoldGreen.Render("+") + tui.Green.Render("/") + tui.BoldGreen.Render("-") + " " +
		tui.Faint.Render("replace container") + " " +
		displayName + " " +
		tui.Faint.Render("on") + " " +
		o.MachineName
}

// StopContainerOperation stops a container on a specific machine.
type StopContainerOperation struct {
	// ServiceName is used for formatting the operation as part of the deployment plan.
	ServiceName string
	ContainerID string
	MachineID   string
	// MachineName is used for formatting the operation as part of the deployment plan.
	MachineName     string
	StopGracePeriod *time.Duration
}

func (o *StopContainerOperation) Execute(ctx context.Context, cluster Client) error {
	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.ServiceName)
	if err := cli.StopContainer(ctx, o.ContainerID, stopOptions(o.StopGracePeriod)); err != nil {
		return fmt.Errorf("stop container: %w", err)
	}
	return nil
}

func (o *StopContainerOperation) Format() string {
	displayName := o.ServiceName + tui.Faint.Render("/") + stringid.TruncateID(o.ContainerID)

	return tui.BoldRed.Render("-") + "   " +
		tui.Faint.Render("stop container") + " " +
		displayName + " " +
		tui.Faint.Render("on") + " " +
		o.MachineName
}

// Backend identifies the replacement that must be ready before a healthy container can be removed.
type Backend struct {
	MachineID   string
	MachineName string
	ID          string
	Spec        api.ServiceSpec
	// Proxies are the machine IDs of the Caddy instances that must confirm the new route.
	Proxies []string
}

func (b Backend) verifyIngress(
	ctx context.Context, cluster Client, owner api.ContainerOperations, old api.ServiceContainer,
) error {
	if !usesCaddy(old.ServiceSpec) && !usesCaddy(b.Spec) {
		return ctx.Err()
	}

	inspect := func() (api.MachineServiceContainer, error) {
		replacement, err := owner.InspectContainer(ctx, b.ID)
		if err != nil {
			return replacement, err
		}
		ctr := replacement.Container
		if replacement.MachineID != b.MachineID || ctr.ID != b.ID ||
			ctr.ServiceID() != old.ServiceID() || !ctr.Healthy() {
			return replacement, fmt.Errorf("replacement %s is missing or unhealthy", b.ID)
		}
		return replacement, nil
	}

	before, err := inspect()
	if err != nil {
		return err
	}
	ports, err := before.Container.ServicePorts()
	if err != nil || !api.PortsEqual(ports, b.Spec.Ports) {
		return fmt.Errorf("replacement %s does not publish the planned ports", b.ID)
	}

	if err := cluster.DrainBackend(ctx, old.ID, before, b.Proxies); err != nil {
		return err
	}

	// Docker can restart the replacement or change its IP while Caddy loads the route.
	after, err := inspect()
	if err != nil {
		return err
	}
	if before.Container.UncloudNetworkIP() != after.Container.UncloudNetworkIP() ||
		before.Container.State.StartedAt != after.Container.State.StartedAt {
		return fmt.Errorf("replacement %s changed during ingress verification", b.ID)
	}
	return ctx.Err()
}

func usesCaddy(spec api.ServiceSpec) bool {
	if spec.Name == api.CaddyServiceName {
		return false
	}
	return spec.CaddyConfig() != "" || slices.ContainsFunc(spec.Ports, func(p api.PortSpec) bool {
		return p.Mode == api.PortModeIngress && (p.Protocol == api.ProtocolHTTP || p.Protocol == api.ProtocolHTTPS)
	})
}

// RemoveContainerOperation stops and removes a container from a specific machine.
type RemoveContainerOperation struct {
	Replacement *Backend
	MachineID   string
	// MachineName is used for formatting the operation as part of the deployment plan.
	MachineName     string
	Container       api.ServiceContainer
	StopGracePeriod *time.Duration
}

func (o *RemoveContainerOperation) Execute(ctx context.Context, cluster Client) error {
	if o.Replacement != nil {
		if err := o.waitForReplacement(ctx, cluster); err != nil {
			return fmt.Errorf("keeping old container %s: %w", o.Container.ID, err)
		}
	}

	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.Container.ServiceSpec.Name)
	err := cli.StopContainer(ctx, o.Container.ID, stopOptions(o.StopGracePeriod))
	if err != nil && !errors.Is(err, api.ErrNotFound) {
		return fmt.Errorf("stop container: %w", err)
	}

	if err = cli.RemoveContainer(ctx, o.Container.ID, container.RemoveOptions{
		// Remove anonymous volumes created by the container.
		RemoveVolumes: true,
	}); err != nil && !errors.Is(err, api.ErrNotFound) {
		return fmt.Errorf("remove container: %w", err)
	}

	return nil
}

// A previous deployment may have started the replacement but never observed it becoming healthy.
func (o *RemoveContainerOperation) waitForReplacement(ctx context.Context, cluster Client) error {
	replacement := o.Replacement
	owner := cluster.OnMachine(replacement.MachineID, replacement.MachineName, replacement.Spec.Name)
	opts := api.WaitContainerHealthyOptions{MonitorPeriod: replacement.Spec.UpdateConfig.MonitorPeriod}
	if err := owner.WaitContainerHealthy(ctx, replacement.ID, opts); err != nil {
		return fmt.Errorf("wait for retained container %s: %w", replacement.ID, err)
	}
	return replacement.verifyIngress(ctx, cluster, owner, o.Container)
}

func (o *RemoveContainerOperation) Format() string {
	displayName := o.Container.ServiceSpec.Name + tui.Faint.Render("/") + o.Container.ShortID()

	return tui.BoldRed.Render("-") + "   " +
		tui.Faint.Render("remove container") + " " +
		displayName + " " +
		tui.Faint.Render("on") + " " +
		o.MachineName
}

// UpdateContainerOperation updates the requested properties of a running container in place without recreating it.
type UpdateContainerOperation struct {
	MachineID string
	// MachineName is used for formatting the operation as part of the deployment plan.
	MachineName string
	Container   api.ServiceContainer
	Options     api.UpdateContainerOptions
}

func (o *UpdateContainerOperation) Execute(ctx context.Context, cluster Client) error {
	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.Container.ServiceSpec.Name)
	if err := cli.UpdateContainer(ctx, o.Container.ID, o.Options); err != nil {
		return fmt.Errorf("update container: %w", err)
	}
	return nil
}

func (o *UpdateContainerOperation) Format() string {
	displayName := o.Container.ServiceSpec.Name + tui.Faint.Render("/") + o.Container.ShortID()

	return tui.BoldYellow.Render("~") + "   " +
		tui.Faint.Render("update container") + " " +
		displayName + " " +
		tui.Faint.Render("on") + " " +
		o.MachineName + " " +
		tui.Faint.Render("(in place)")
}

// stopOptions converts a stop grace period duration to Docker container stop options.
func stopOptions(gracePeriod *time.Duration) container.StopOptions {
	if gracePeriod == nil {
		return container.StopOptions{}
	}
	t := int(gracePeriod.Seconds())
	return container.StopOptions{Timeout: &t}
}
