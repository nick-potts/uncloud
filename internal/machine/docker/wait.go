package docker

import (
	"context"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func (s *Server) WaitForExit(ctx context.Context, id *wrapperspb.StringValue) (*wrapperspb.Int64Value, error) {
	// NotRunning also returns the exit code if the hook finished before this RPC arrived.
	result, failures := s.client.ContainerWait(ctx, id.Value, container.WaitConditionNotRunning)
	select {
	case err := <-failures:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, status.Errorf(codes.Internal, "wait for container %s: %v", id.Value, err)
	case exit := <-result:
		if exit.Error != nil {
			return nil, status.Error(codes.Internal, exit.Error.Message)
		}
		return wrapperspb.Int64(exit.StatusCode), nil
	}
}

// WaitHealthy waits for Docker to report a healthy container. Without a health check,
// the container must still be running at the end of the monitor period.
func (s *Server) WaitHealthy(ctx context.Context, req *pb.HealthRequest) (*emptypb.Empty, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Subscribe before inspecting so we don't miss a health change between the two calls.
	changes, failures := s.client.Events(ctx, events.ListOptions{
		Filters: filters.NewArgs(filters.Arg("container", req.Id)),
	})
	monitor := time.Duration(req.MonitorNanos)
	grace := time.After(monitor)
	var deadline <-chan time.Time

	for {
		inspect, err := s.client.ContainerInspect(ctx, req.Id)
		if err != nil {
			return nil, err
		}
		ctr := api.Container{InspectResponse: inspect}
		hasHealthcheck := ctr.HasHealthcheck()
		if hasHealthcheck && deadline == nil {
			deadline = time.After(healthcheckTimeout(ctr.Config.Healthcheck))
		}

		healthReported := hasHealthcheck && ctr.State.Health != nil
		monitored := !hasHealthcheck && grace == nil
		if ctr.Healthy() && (healthReported || monitored) {
			return &emptypb.Empty{}, nil
		}

		// Docker may still be running its first check when the monitor period ends.
		checkPending := hasHealthcheck && ctr.State.Running && !ctr.State.Restarting &&
			(ctr.State.Health == nil || ctr.State.Health.Status == container.Starting)
		if grace == nil && !checkPending {
			return nil, status.Errorf(codes.FailedPrecondition, "container %s unhealthy after %s: %s (exit %d)",
				req.Id, monitor, ctr.State.Status, ctr.State.ExitCode)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-failures:
			return nil, status.Errorf(codes.Unavailable, "watch Docker health: %v", err)
		case <-deadline:
			return nil, status.Error(codes.DeadlineExceeded, "Docker health check timed out")
		case <-grace:
			grace = nil
		case <-changes:
		}
	}
}

// healthcheckTimeout accounts for Docker's defaults and allows five seconds for scheduling delays.
func healthcheckTimeout(hc *container.HealthConfig) time.Duration {
	interval := hc.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	timeout := hc.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	retries := hc.Retries
	if retries <= 0 {
		retries = 3
	}
	return hc.StartPeriod + time.Duration(retries)*(interval+timeout) + 5*time.Second
}
