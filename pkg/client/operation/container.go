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

// RunContainerOperation starts a new or previously created replica.
// Replaces identifies the old replica to retire in this step.
type RunContainerOperation struct {
	ServiceID              string
	Spec                   api.ServiceSpec
	MachineID, MachineName string
	CreatedID              string
	Replaces               *api.ServiceContainer
	Order                  string
	SkipHealthMonitor      bool
	Result                 Backend
}

func (o *RunContainerOperation) Execute(ctx context.Context, cluster Client) error {
	cli := cluster.OnMachine(o.MachineID, o.MachineName, o.Spec.Name)
	old := o.Replaces
	label := "container"
	if old != nil {
		label = "new container"
	}

	// Prepare the image before interrupting a stop-first service.
	id, startCtx := o.CreatedID, ctx
	if id == "" {
		resp, err := cli.CreateContainer(ctx, o.ServiceID, o.Spec)
		if err != nil {
			return fmt.Errorf("create %s: %w", label, err)
		}
		id = resp.ID
		startCtx = cliprogress.WithEventID(ctx, cliprogress.NewContainerEventID(ctx, resp.Name, o.MachineName))
	}

	stopFirst := old != nil && o.Order == api.UpdateOrderStopFirst
	stopped := false
	if stopFirst {
		ctr, err := cli.InspectContainer(ctx, old.ID)
		if err != nil {
			return fmt.Errorf("inspect old container: %w", err)
		}
		if ctr.Container.State.Running {
			if err := cli.StopContainer(ctx, old.ID, stopOptions(o.Spec.Container.StopGracePeriod)); err != nil {
				return fmt.Errorf("stop old container: %w", err)
			}
			stopped = true
		}
	}

	if err := cli.StartContainer(startCtx, id); err != nil {
		return fmt.Errorf("start %s: %w", label, err)
	}
	if !o.SkipHealthMonitor {
		opts := api.WaitContainerHealthyOptions{MonitorPeriod: o.Spec.UpdateConfig.MonitorPeriod}
		if err := cli.WaitContainerHealthy(startCtx, id, opts); err != nil {
			name := o.Spec.Name + "/" + stringid.TruncateID(id)
			if ctx.Err() != nil {
				// Leave the interrupted replica running for the next deploy.
				return fmt.Errorf("wait for %s '%s' to become healthy: %w", label, name, ctx.Err())
			}
			failure := fmt.Errorf("%s '%s' failed to become healthy: %w", label, name, err)
			if old != nil {
				failure = o.rollback(ctx, cli, id, name, stopped, failure)
			}
			return &ContainerHealthError{error: failure, ServiceName: o.Spec.Name, ContainerID: id, MachineName: o.MachineName}
		}
	}

	o.Result.MachineID, o.Result.MachineName = o.MachineID, o.MachineName
	o.Result.ID, o.Result.Spec = id, o.Spec
	if old == nil {
		return nil
	}
	if !stopFirst {
		if old.Healthy() {
			if err := o.Result.verify(ctx, cluster, *old, false); err != nil {
				return fmt.Errorf("keeping old container %s: %w", old.ID, err)
			}
		}
		if err := cli.StopContainer(ctx, old.ID, stopOptions(o.Spec.Container.StopGracePeriod)); err != nil {
			return fmt.Errorf("stop old container: %w", err)
		}
	}
	if err := cli.RemoveContainer(ctx, old.ID, container.RemoveOptions{RemoveVolumes: true}); err != nil {
		return fmt.Errorf("remove old container: %w", err)
	}
	return nil
}

func (o *RunContainerOperation) rollback(ctx context.Context, cli api.ContainerOperations, id, name string, stopped bool, failure error) error {
	// Preserve the unhealthy progress line and leave the failed replica for inspection.
	_ = cli.StopContainer(progress.WithContextWriter(ctx, nil), id, stopOptions(o.Spec.Container.StopGracePeriod))
	failure = fmt.Errorf("%w. It's stopped and available for inspection. View logs with 'uc logs %s'", failure, name)
	if !stopped {
		return failure
	}
	old := o.Replaces
	oldName := old.ServiceSpec.Name + "/" + old.ShortID()
	if err := cli.StartContainer(ctx, old.ID); err != nil {
		return fmt.Errorf("%w. Rolled back to old container '%s' but failed to restart it: %w", failure, oldName, err)
	}
	return fmt.Errorf("%w. Rolled back to old container '%s'", failure, oldName)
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

// Backend identifies the container retained by a rolling plan. A preceding
// run or replacement fills in the ID when the plan moves a replica.
type Backend struct {
	MachineID, MachineName, ID string
	Spec                       api.ServiceSpec
	Proxies                    []string
}

func (b Backend) verify(ctx context.Context, cluster Client, old api.ServiceContainer, wait bool) error {
	cli := cluster.OnMachine(b.MachineID, b.MachineName, b.Spec.Name)
	service := old.ServiceID()
	if wait {
		opts := api.WaitContainerHealthyOptions{MonitorPeriod: b.Spec.UpdateConfig.MonitorPeriod}
		if err := cli.WaitContainerHealthy(ctx, b.ID, opts); err != nil {
			return fmt.Errorf("wait for retained container %s: %w", b.ID, err)
		}
	}
	if !usesCaddy(old.ServiceSpec) && !usesCaddy(b.Spec) {
		return ctx.Err()
	}
	inspect := func() (api.MachineServiceContainer, error) {
		mc, err := cli.InspectContainer(ctx, b.ID)
		if err != nil {
			return mc, err
		}
		if mc.MachineID != b.MachineID || mc.Container.ID != b.ID || mc.Container.ServiceID() != service || !mc.Container.Healthy() {
			return mc, fmt.Errorf("replacement %s is missing or unhealthy", b.ID)
		}
		return mc, nil
	}
	before, err := inspect()
	if err != nil {
		return err
	}
	ports, err := before.Container.ServicePorts()
	if err != nil || !api.PortsEqual(ports, b.Spec.Ports) {
		return fmt.Errorf("replacement %s does not publish the planned ports", b.ID)
	}
	if err = cluster.DrainBackend(ctx, old.ID, before, b.Proxies); err != nil {
		return err
	}
	after, err := inspect()
	if err != nil {
		return err
	}
	if before.Container.UncloudNetworkIP() != after.Container.UncloudNetworkIP() || before.Container.State.StartedAt != after.Container.State.StartedAt {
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
		if err := o.Replacement.verify(ctx, cluster, o.Container, true); err != nil {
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
