package caddy

import (
	"strings"
	"testing"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client"
	"github.com/stretchr/testify/assert"
)

func TestResolveDeploymentOptions(t *testing.T) {
	t.Parallel()

	const (
		customImage  = "example.com/caddy:1.2.3"
		customConfig = "{\n\tdebug\n}"
	)
	machines := api.Placement{Machines: []string{"m1", "m2"}}

	// A service with a custom image, config, and machines that has the given labels.
	service := func(labels ...string) api.ServiceSpec {
		spec := api.ServiceSpec{
			Name:      client.CaddyServiceName,
			Caddy:     &api.CaddySpec{Config: customConfig},
			Container: api.ContainerSpec{Image: customImage},
			Placement: machines,
		}
		if len(labels) > 0 {
			spec.Labels = make(map[string]string, len(labels))
			for _, label := range labels {
				spec.Labels[label] = ""
			}
		}
		return spec
	}

	tests := []struct {
		name    string
		current api.ServiceSpec
		opts    deployOptions
		config  string
		want    client.CaddyDeploymentOptions
	}{
		{
			name: "no service gets the defaults",
		},
		{
			name:    "service that isn't managed gets the defaults",
			current: service(),
		},
		{
			name:    "managed service follows the default image and config and keeps machines",
			current: service(api.LabelCaddyManaged),
			want:    client.CaddyDeploymentOptions{Placement: machines},
		},
		{
			name:    "custom image is kept and config follows the default",
			current: service(api.LabelCaddyManaged, api.LabelCaddyImageCustom),
			want:    client.CaddyDeploymentOptions{Image: customImage, Placement: machines},
		},
		{
			name:    "custom config is kept and image follows the latest version",
			current: service(api.LabelCaddyManaged, api.LabelCaddyConfigCustom),
			want:    client.CaddyDeploymentOptions{Config: new(customConfig), Placement: machines},
		},
		{
			name:    "custom image and config are kept",
			current: service(api.LabelCaddyManaged, api.LabelCaddyImageCustom, api.LabelCaddyConfigCustom),
			want:    client.CaddyDeploymentOptions{Image: customImage, Config: new(customConfig), Placement: machines},
		},
		{
			name: "custom empty config is kept",
			current: api.ServiceSpec{
				Name:   client.CaddyServiceName,
				Labels: map[string]string{api.LabelCaddyManaged: "", api.LabelCaddyConfigCustom: ""},
			},
			want: client.CaddyDeploymentOptions{Config: new("")},
		},
		{
			name:    "image flag overrides the current image",
			current: service(api.LabelCaddyManaged, api.LabelCaddyImageCustom),
			opts:    deployOptions{image: "caddy:2", imageChanged: true},
			want:    client.CaddyDeploymentOptions{Image: "caddy:2", Placement: machines},
		},
		{
			name:    "empty image flag resets to the latest version",
			current: service(api.LabelCaddyManaged, api.LabelCaddyImageCustom),
			opts:    deployOptions{imageChanged: true},
			want:    client.CaddyDeploymentOptions{Placement: machines},
		},
		{
			name:    "caddyfile flag overrides the current config",
			current: service(api.LabelCaddyManaged),
			opts:    deployOptions{caddyfile: "global.Caddyfile", caddyfileChanged: true},
			config:  "{\n\tstorage redis\n}",
			want:    client.CaddyDeploymentOptions{Config: new("{\n\tstorage redis\n}"), Placement: machines},
		},
		{
			name:    "caddyfile flag with an empty file sets a custom empty config",
			current: service(api.LabelCaddyManaged),
			opts:    deployOptions{caddyfile: "empty.Caddyfile", caddyfileChanged: true},
			want:    client.CaddyDeploymentOptions{Config: new(""), Placement: machines},
		},
		{
			name:    "empty caddyfile flag resets to the default config",
			current: service(api.LabelCaddyManaged, api.LabelCaddyConfigCustom),
			opts:    deployOptions{caddyfileChanged: true},
			want:    client.CaddyDeploymentOptions{Placement: machines},
		},
		{
			name:    "machine flag overrides the current machines",
			current: service(api.LabelCaddyManaged),
			opts:    deployOptions{machines: []string{"m3,m4", "m5"}, machinesChanged: true},
			want:    client.CaddyDeploymentOptions{Placement: api.Placement{Machines: []string{"m3", "m4", "m5"}}},
		},
		{
			name:    "empty machine flag resets to all machines",
			current: service(api.LabelCaddyManaged),
			opts:    deployOptions{machines: []string{}, machinesChanged: true},
		},
		{
			name:    "flags apply to a service that isn't managed",
			current: service(),
			opts: deployOptions{
				image: "caddy:2", imageChanged: true,
				caddyfile: "global.Caddyfile", caddyfileChanged: true,
				machines: []string{"m3"}, machinesChanged: true,
			},
			config: customConfig,
			want: client.CaddyDeploymentOptions{
				Image:     "caddy:2",
				Config:    new(customConfig),
				Placement: api.Placement{Machines: []string{"m3"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveDeploymentOptions(tt.current, tt.opts, tt.config))
		})
	}
}

func TestDeploymentWarnings(t *testing.T) {
	current := api.ServiceSpec{Name: "caddy", Caddy: &api.CaddySpec{Config: "{\n storage redis\n}"}}
	target := api.ServiceSpec{Name: "caddy"}
	warnings := strings.Join(deploymentWarnings(current, target, deployOptions{}), "\n")
	assert.Contains(t, warnings, "doesn't manage")
	assert.Contains(t, warnings, "from 'redis' to local")
	assert.Contains(t, warnings, "--caddyfile")
	current.Labels = map[string]string{api.LabelCaddyManaged: ""}
	assert.Empty(t, deploymentWarnings(current, current, deployOptions{}))
	assert.Empty(t, deploymentWarnings(api.ServiceSpec{}, target, deployOptions{}))
	warnings = strings.Join(deploymentWarnings(current, target, deployOptions{caddyfileChanged: true}), "\n")
	assert.Contains(t, warnings, "from 'redis' to local")
	assert.NotContains(t, warnings, "--caddyfile")
}
