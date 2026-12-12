package compose

import (
	"context"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/client/deploy"
	"github.com/psviderski/uncloud/pkg/client/operation"
)

// Plan holds the compose-level deployment plan with volume and service operations.
type Plan struct {
	Volumes  []*operation.CreateVolumeOperation
	Services []*deploy.ServicePlan
}

// IsEmpty returns true if the plan has no volume or service operations.
func (p *Plan) IsEmpty() bool {
	return len(p.Volumes) == 0 && len(p.Services) == 0
}

// ImageTargets lists the machines that will create a container from each
// image. A resumed container already owns its image on the destination.
func (p Plan) ImageTargets() map[string][]string {
	targets := make(map[string][]string)
	for _, service := range p.Services {
		image := service.Spec.Container.Image
		for _, op := range service.Operations {
			var id string
			switch op := op.(type) {
			case *operation.RunContainerOperation:
				if op.CreatedID == "" {
					id = op.MachineID
				}
			case *operation.RunPreDeployOperation:
				id = op.MachineID
			}
			if id != "" && !slices.Contains(targets[image], id) {
				targets[image] = append(targets[image], id)
			}
		}
	}
	return targets
}

// Format renders the entire deployment plan as a styled tree with a summary footer.
func (p *Plan) Format() string {
	var out strings.Builder

	// Format volume operations.
	for _, op := range p.Volumes {
		out.WriteString(op.Format())
		out.WriteString("\n")
	}
	if len(p.Volumes) > 0 {
		out.WriteString("\n")
	}

	// Format service plans.
	for _, svcPlan := range p.Services {
		out.WriteString(svcPlan.Format())
		out.WriteString("\n")
	}

	// Format summary footer.
	summary := p.formatSummary()
	out.WriteString(tui.Faint.Render(strings.Repeat("─", lipgloss.Width(summary))))
	out.WriteString("\n")
	out.WriteString(summary)
	out.WriteString("\n")

	return out.String()
}

// formatSummary counts all operations across the plan and renders the summary footer.
func (p *Plan) formatSummary() string {
	return deploy.FormatComposeSummary(p.Volumes, p.Services)
}

// Execute runs all volume operations followed by all service operations.
func (p *Plan) Execute(ctx context.Context, cli operation.Client) error {
	for _, op := range p.Volumes {
		if err := op.Execute(ctx, cli); err != nil {
			return err
		}
	}
	for _, sp := range p.Services {
		if err := sp.Execute(ctx, cli); err != nil {
			return err
		}
	}
	return nil
}
