package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/distribution/reference"
	"github.com/psviderski/uncloud/internal/cli/tui"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
	"github.com/psviderski/uncloud/pkg/client/operation"
)

type Client interface {
	operation.Client
	scheduler.Client
	api.DNSClient
}

type ServicePlan struct {
	ServiceID   string
	ServiceName string
	// IsNewService indicates this plan creates a new service (first deployment) rather than updating an existing one.
	IsNewService bool
	// Spec is the desired service spec being deployed.
	Spec       api.ServiceSpec
	Operations []operation.Operation
}

func (sp *ServicePlan) Execute(ctx context.Context, cli operation.Client) error {
	for _, op := range sp.Operations {
		if err := op.Execute(ctx, cli); err != nil {
			return err
		}
	}
	return nil
}

// Format renders the service plan as a styled block with a spec diff and nested container operations.
func (sp *ServicePlan) Format() string {
	// Determine service-level operation type and extract the old spec from container operations.
	// Containers may have different specs after a failed deployment. The first replaced container determines the old
	// spec for the diff because a container updated in place already has the new image. Otherwise, fallback to the
	// first updated container and then the first removed one.
	var hasRun bool
	var replacedSpec, updatedSpec, removedSpec *api.ServiceSpec
	for _, op := range sp.Operations {
		switch o := op.(type) {
		case *operation.RunContainerOperation:
			if o.Replaces == nil {
				hasRun = true
			} else if replacedSpec == nil {
				replacedSpec = &o.Replaces.ServiceSpec
			}
		case *operation.UpdateContainerOperation:
			if updatedSpec == nil {
				updatedSpec = &o.Container.ServiceSpec
			}
		case *operation.RemoveContainerOperation:
			if removedSpec == nil {
				removedSpec = &o.Container.ServiceSpec
			}
		}
	}
	oldSpec := cmp.Or(replacedSpec, updatedSpec, removedSpec)

	var out strings.Builder
	if sp.IsNewService {
		out.WriteString(tui.BoldGreen.Render("+") + " create service ")
	} else {
		out.WriteString(tui.BoldYellow.Render("~") + " update service ")
	}
	out.WriteString(tui.NameStyle.Render(sp.ServiceName))
	if sp.Spec.Mode == api.ServiceModeGlobal {
		out.WriteString(" " + tui.Faint.Render("(global)"))
	}
	out.WriteString("\n")

	// Build spec diff table: columns are [modifier, attribute, value or change].
	// TODO: print diff for all changed attributes, not just image, replicas, and labels.
	//  Consider reusing the logic in EvalContainerSpecChange to return a structured diff.
	specTable := table.New().
		Border(lipgloss.Border{}).
		BorderTop(false).BorderBottom(false).
		BorderLeft(false).BorderRight(false).
		BorderHeader(false).BorderColumn(false).
		StyleFunc(func(row, col int) lipgloss.Style {
			switch col {
			case 0: // Modifier column.
				return tui.Yellow.Width(2)
			case 1: // Attribute column.
				return tui.Faint.PaddingRight(1)
			default:
				return lipgloss.NewStyle()
			}
		})

	switch {
	case oldSpec != nil:
		mod := ""
		if oldSpec.Container.Image != sp.Spec.Container.Image {
			mod = "~"
		}
		specTable.Row(mod, "image:", formatImageDiff(oldSpec.Container.Image, sp.Spec.Container.Image))
	case sp.IsNewService:
		// Compare the remaining attributes against an empty service.
		oldSpec = &api.ServiceSpec{}
		specTable.Row("", "image:", tui.FormatImage(sp.Spec.Container.Image, tui.Green))
	default:
		// Only adding containers to an up-to-date service.
		specTable.Row("", "image:", tui.FormatImage(sp.Spec.Container.Image, tui.NoStyle))
	}

	// Caddy config row.
	if oldSpec != nil {
		mod, value := formatCaddyConfigDiff(oldSpec.CaddyConfig(), sp.Spec.CaddyConfig(), sp.IsNewService)
		if value != "" {
			specTable.Row(mod, "caddy config:", value)
		}
	}

	scaling := !sp.IsNewService && (hasRun || removedSpec != nil)
	if sp.Spec.Mode == api.ServiceModeReplicated && (sp.Spec.Replicas > 1 || scaling) {
		replicas := fmt.Sprint(sp.Spec.Replicas)
		mod := ""
		if scaling {
			mod = "~"
		}
		if sp.IsNewService || scaling {
			replicas = tui.Green.Render(replicas)
		}
		specTable.Row(mod, "replicas:", replicas)
	}

	specDiff := specTable.String() + "\n"

	// Render the labels outside the table because they span multiple lines.
	if oldSpec != nil {
		specDiff += formatLabelsDiff("labels:", oldSpec.Labels, sp.Spec.Labels, sp.IsNewService)
		specDiff += formatLabelsDiff("container labels:", oldSpec.Container.Labels, sp.Spec.Container.Labels,
			sp.IsNewService)
	}

	treePrefix := tui.Faint.Render("  │ ")
	for line := range strings.Lines(specDiff) {
		out.WriteString(treePrefix + line)
	}

	// Blank separator line before container operations.
	out.WriteString(tui.Faint.Render("  │"))
	out.WriteString("\n")

	// Format each container operation.
	opsCount := len(sp.Operations)
	for i, op := range sp.Operations {
		connector := tui.Faint.Render("  ├──")
		if i == opsCount-1 {
			connector = tui.Faint.Render("  ╰──")
		}
		out.WriteString(connector + " " + op.Format())
		out.WriteString("\n")
	}

	return out.String()
}

// FormatSummary counts operations in the service plan and renders a styled summary line.
func (sp *ServicePlan) FormatSummary() string {
	return formatSummary(nil, []*ServicePlan{sp}, false)
}

// FormatComposeSummary groups resumed containers with creates in the project footer.
func FormatComposeSummary(volumes []*operation.CreateVolumeOperation, services []*ServicePlan) string {
	return formatSummary(volumes, services, true)
}

func formatSummary(volumes []*operation.CreateVolumeOperation, services []*ServicePlan, groupResumes bool) string {
	machines := make(map[string]bool)
	creates := len(volumes)
	var resumes, startFirst, stopFirst, updates, removes int
	for _, v := range volumes {
		machines[v.MachineID] = true
	}
	for _, service := range services {
		for _, op := range service.Operations {
			switch o := op.(type) {
			case *operation.RunContainerOperation:
				machines[o.MachineID] = true
				switch {
				case o.Replaces != nil && o.Order == api.UpdateOrderStopFirst:
					stopFirst++
				case o.Replaces != nil:
					startFirst++
				case !groupResumes && o.CreatedID != "":
					resumes++
				default:
					creates++
				}
			case *operation.UpdateContainerOperation:
				machines[o.MachineID] = true
				updates++
			case *operation.RemoveContainerOperation:
				machines[o.MachineID] = true
				removes++
			case *operation.StopContainerOperation:
				// A later operation removes the stopped container.
				machines[o.MachineID] = true
			}
		}
	}

	var parts []string
	add := func(count int, label string, style lipgloss.Style) {
		if count > 0 {
			parts = append(parts, style.Bold(true).Render(strconv.Itoa(count))+" "+style.Render(label))
		}
	}
	add(creates, "create", tui.Green)
	add(resumes, "resume", tui.Green)
	add(startFirst, "replace (start-first)", tui.Green)
	add(stopFirst, "replace (stop-first)", tui.Yellow)
	add(updates, "update (in place)", tui.Yellow)
	add(removes, "remove", tui.Red)

	word := "machines"
	if len(machines) == 1 {
		word = "machine"
	}
	parts = append(parts, "across "+tui.Bold.Render(strconv.Itoa(len(machines)))+" "+word)
	return strings.Join(parts, " "+tui.Faint.Render("·")+" ")
}

// formatImageDiff formats the image for display. If oldImage is empty, it formats newImage as a new (green) value.
// Otherwise, it renders the diff between oldImage and newImage.
func formatImageDiff(oldImage, newImage string) string {
	if oldImage == "" {
		return tui.FormatImage(newImage, tui.Green)
	}

	if oldImage == newImage {
		return tui.FormatImage(newImage, tui.NoStyle)
	}

	oldRef, _ := reference.ParseDockerRef(oldImage)
	newRef, _ := reference.ParseDockerRef(newImage)

	// ParseDockerRef drops the tag on digested references, so only two tags can use the short diff.
	oldTagged, oldOk := oldRef.(reference.NamedTagged)
	newTagged, newOk := newRef.(reference.NamedTagged)
	if oldOk && newOk && reference.FamiliarName(oldRef) == reference.FamiliarName(newRef) {
		return reference.FamiliarName(newRef) +
			tui.Faint.Render(":") +
			tui.Red.Render(oldTagged.Tag()) + " " +
			tui.Faint.Render("→") + " " +
			tui.Green.Render(newTagged.Tag())
	}

	// Show full references for digests, different repositories and unparsed images.
	return tui.FormatImage(oldImage, tui.Red) + " " +
		tui.Faint.Render("→") + " " +
		tui.FormatImage(newImage, tui.Green)
}

// formatCaddyConfigDiff returns the modifier and the number of added and removed lines in the Caddy config. It omits
// the config content because it can be large. It returns an empty value if the configs are the same.
func formatCaddyConfigDiff(oldConfig, newConfig string, isNewService bool) (mod, value string) {
	if oldConfig == newConfig {
		return "", ""
	}

	// Count lines regardless of their order, which is enough for a summary and doesn't require a diff algorithm.
	remaining := make(map[string]int)
	var removed int
	if oldConfig != "" {
		for line := range strings.SplitSeq(oldConfig, "\n") {
			remaining[line]++
			removed++
		}
	}
	var added int
	if newConfig != "" {
		for line := range strings.SplitSeq(newConfig, "\n") {
			if remaining[line] > 0 {
				remaining[line]--
				removed--
			} else {
				added++
			}
		}
	}

	var parts []string
	if added > 0 {
		parts = append(parts, tui.Green.Render("+"+strconv.Itoa(added)))
	}
	if removed > 0 {
		parts = append(parts, tui.Red.Render("-"+strconv.Itoa(removed)))
	}

	switch {
	case added+removed == 0:
		value = "changed"
	case added+removed == 1:
		value = parts[0] + " line"
	default:
		value = strings.Join(parts, " ") + " lines"
	}

	switch {
	case isNewService:
		mod = ""
	case oldConfig == "":
		mod = tui.Green.Render("+")
	case newConfig == "":
		mod = tui.Red.Render("-")
	default:
		mod = "~"
	}

	return mod, value
}

// formatLabelsDiff renders a block with the attribute name followed by a nested line for each added, changed, or
// removed label, sorted by key. It returns an empty string if the labels are the same.
func formatLabelsDiff(attribute string, oldLabels, newLabels map[string]string, isNewService bool) string {
	if maps.Equal(oldLabels, newLabels) {
		return ""
	}
	keys := make([]string, 0, len(oldLabels)+len(newLabels))
	keys = slices.AppendSeq(keys, maps.Keys(oldLabels))
	keys = slices.AppendSeq(keys, maps.Keys(newLabels))
	slices.Sort(keys)

	var lines strings.Builder
	for _, key := range slices.Compact(keys) {
		oldValue, inOld := oldLabels[key]
		newValue, inNew := newLabels[key]

		var mod, diff string
		switch {
		case !inOld:
			mod = tui.Green.Render("+")
			// All attributes of a new service are new so only the green color marks them, without a modifier.
			if isNewService {
				mod = " "
			}
			diff = tui.Green.Render(key+tui.Faint.Render("=")) + tui.Green.Render(formatLabelValue(newValue))
		case !inNew:
			mod = tui.Red.Render("-")
			diff = tui.Red.Render(key+tui.Faint.Render("=")) + tui.Red.Render(formatLabelValue(oldValue))
		case oldValue != newValue:
			mod = tui.Yellow.Render("~")
			diff = key +
				tui.Faint.Render("=") +
				tui.Red.Render(formatLabelValue(oldValue)) + " " +
				tui.Faint.Render("→") + " " +
				tui.Green.Render(formatLabelValue(newValue))
		default:
			continue
		}

		lines.WriteString("    " + mod + " " + diff + "\n")
	}

	blockMod := tui.Yellow.Render("~")
	switch {
	case isNewService:
		blockMod = " "
	case len(oldLabels) == 0:
		blockMod = tui.Green.Render("+")
	case len(newLabels) == 0:
		blockMod = tui.Red.Render("-")
	}

	return blockMod + " " + tui.Faint.Render(attribute) + "\n" + lines.String()
}

// formatLabelValue returns the label value on a single line. It quotes and escapes empty values and values with
// non-printable characters such as newlines so that they're visible in the diff. Other values are returned as is.
func formatLabelValue(value string) string {
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(value)
	}
	return value
}

// PlanVolumes reserves missing volumes in the same placement snapshot the
// service plan will use. Nothing is created until both plans succeed.
func PlanVolumes(state *scheduler.ClusterState, serviceSpecs []api.ServiceSpec) ([]*operation.CreateVolumeOperation, error) {
	volumeScheduler, err := scheduler.NewVolumeScheduler(state, serviceSpecs)
	if err != nil {
		return nil, fmt.Errorf("init volume scheduler: %w", err)
	}
	scheduledVolumes, err := volumeScheduler.Schedule()
	if err != nil {
		return nil, fmt.Errorf("schedule volumes: %w", err)
	}

	// Generate operations to create scheduled missing volumes.
	var ops []*operation.CreateVolumeOperation
	for machineID, volumes := range scheduledVolumes {
		for _, v := range volumes {
			machineName := machineID
			if m, ok := state.Machine(machineID); ok {
				machineName = m.Info.Name
			}

			ops = append(ops, &operation.CreateVolumeOperation{
				MachineID:   machineID,
				MachineName: machineName,
				VolumeSpec:  v,
			})
		}
	}

	return ops, nil
}

// PlanScale returns the scaling plan and the replica count from the same complete inspection.
func PlanScale(ctx context.Context, cli Client, nameOrID string, replicas uint) (ServicePlan, uint, error) {
	if replicas == 0 {
		return ServicePlan{}, 0, errors.New("scaling to zero replicas is not supported")
	}
	state, err := scheduler.InspectClusterState(ctx, cli, false, nameOrID)
	if err != nil {
		return ServicePlan{}, 0, fmt.Errorf("inspect cluster state: %w", err)
	}

	svc, found := state.Services[nameOrID]
	for _, candidate := range state.Services {
		if candidate.ID == nameOrID {
			svc, found = candidate, true
			break
		}
	}
	if !found {
		return ServicePlan{}, 0, api.ErrNotFound
	}
	if svc.Mode != api.ServiceModeReplicated {
		return ServicePlan{}, 0, fmt.Errorf("scaling is only supported for services in %s mode, service '%s' is in %s mode",
			api.ServiceModeReplicated, svc.Name, svc.Mode)
	}
	current := uint(len(svc.Containers))
	if current == 0 {
		return ServicePlan{}, 0, fmt.Errorf("service %q has no replicas to scale", svc.Name)
	}

	// TODO: Let the user choose a spec if a failed deployment left different versions.
	spec := svc.Containers[0].Container.ServiceSpec
	if spec.Name != svc.Name {
		return ServicePlan{}, 0, fmt.Errorf("service %q has a replica with a spec for %q", svc.Name, spec.Name)
	}
	spec.Replicas = replicas
	if current == replicas {
		plan, err := newEmptyServicePlan(&svc, spec)
		return plan, current, err
	}
	if len(spec.MountedDockerVolumes()) > 0 {
		if err := state.InspectVolumes(ctx, cli); err != nil {
			return ServicePlan{}, 0, err
		}
	}
	plan, err := PlanServiceWithState(ctx, cli, state, spec, Options{})
	return plan, current, err
}

// PlanService inspects the service and its placement before planning a rolling deployment.
func PlanService(ctx context.Context, cli Client, spec api.ServiceSpec, opts Options) (ServicePlan, error) {
	state, err := scheduler.InspectClusterState(ctx, cli, len(spec.MountedDockerVolumes()) != 0, spec.Name)
	if err != nil {
		return ServicePlan{}, fmt.Errorf("inspect cluster state: %w", err)
	}
	return PlanServiceWithState(ctx, cli, state, spec, opts)
}

// PlanServiceWithState plans against the same owner replies as the other services in this command.
func PlanServiceWithState(ctx context.Context, cli Client, state *scheduler.ClusterState, spec api.ServiceSpec, opts Options) (ServicePlan, error) {
	if err := spec.Validate(); err != nil {
		return ServicePlan{}, fmt.Errorf("invalid deployment: invalid service spec: %w", err)
	}
	if err := api.ValidateCaddyStorage(spec.CaddyConfig()); err != nil {
		return ServicePlan{}, fmt.Errorf("invalid deployment: %w", err)
	}
	var svc *api.Service
	if current, ok := state.Services[spec.Name]; ok {
		svc = &current
		if err := validateUpdate(svc, spec); err != nil {
			return ServicePlan{}, fmt.Errorf("invalid deployment: %w", err)
		}
	}
	resolvedSpec, err := resolve(ctx, cli, spec)
	if err != nil {
		return ServicePlan{}, fmt.Errorf("resolve service spec: %w", err)
	}
	plan, err := opts.plan(state, svc, resolvedSpec)
	if err != nil {
		return ServicePlan{}, fmt.Errorf("create plan using rolling strategy: %w", err)
	}
	return plan, nil
}

func validateUpdate(svc *api.Service, spec api.ServiceSpec) error {
	for _, ctr := range svc.Containers {
		if err := api.ValidateCaddyStorage(ctr.Container.ServiceSpec.CaddyConfig()); err != nil {
			return fmt.Errorf("existing service %s: %w", svc.Name, err)
		}
	}
	if svc.Name != spec.Name {
		return errors.New("service name cannot be changed")
	}

	// Resolve the default mode if not specified.
	mode := spec.Mode
	if mode == "" {
		mode = api.ServiceModeReplicated
	}

	if mode != svc.Mode {
		return errors.New("service mode cannot be changed")
	}

	return nil
}
