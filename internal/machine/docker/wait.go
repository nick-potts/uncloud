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

// Arm the event stream before inspecting so an early transition cannot be lost.
// The timer enforces the deployment grace period even if no more events arrive.
func (s *Server) WaitHealthy(ctx context.Context, req *pb.HealthRequest) (*emptypb.Empty, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changes, failures := s.client.Events(ctx, events.ListOptions{Filters: filters.NewArgs(filters.Arg("container", req.Id))})
	grace := time.After(time.Duration(req.MonitorNanos))
	var limit <-chan time.Time
	for {
		inspect, err := s.client.ContainerInspect(ctx, req.Id)
		if err != nil {
			return nil, err
		}
		ctr := api.Container{InspectResponse: inspect}
		hc := ctr.Config.Healthcheck
		checked := ctr.HasHealthcheck()
		if checked && limit == nil {
			interval, timeout, retries := hc.Interval, hc.Timeout, hc.Retries
			if interval <= 0 {
				interval = 30 * time.Second
			}
			if timeout <= 0 {
				timeout = 30 * time.Second
			}
			if retries <= 0 {
				retries = 3
			}
			limit = time.After(hc.StartPeriod + time.Duration(retries)*(interval+timeout) + 5*time.Second)
		}
		if ctr.Healthy() && ((checked && ctr.State.Health != nil) || (!checked && grace == nil)) {
			return &emptypb.Empty{}, nil
		}
		pending := checked && ctr.State.Running && !ctr.State.Restarting && (ctr.State.Health == nil || ctr.State.Health.Status == container.Starting)
		if grace == nil && !pending {
			return nil, status.Errorf(codes.FailedPrecondition, "container %s unhealthy after %s: %s (exit %d)", req.Id, time.Duration(req.MonitorNanos), ctr.State.Status, ctr.State.ExitCode)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-failures:
			return nil, status.Errorf(codes.Unavailable, "watch Docker health: %v", err)
		case <-limit:
			return nil, status.Error(codes.DeadlineExceeded, "Docker health check timed out")
		case <-grace:
			grace = nil
		case <-changes:
		}
	}
}
