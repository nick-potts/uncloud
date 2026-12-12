package client

import (
	"testing"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsNewerCaddyImage(t *testing.T) {
	t.Parallel()

	const repo = "caddy"
	for _, tt := range []struct {
		name  string
		image string
		other string
		want  bool
	}{
		{name: "newer major version", image: repo + ":1.0.0", other: repo + ":0.1.3", want: true},
		{name: "newer minor version", image: repo + ":0.2.0", other: repo + ":0.1.3", want: true},
		{name: "same", image: repo + ":0.1.3", other: repo + ":0.1.3"},
		{name: "older", image: repo + ":0.1.2", other: repo + ":0.1.3"},
		{name: "different repo", image: "example.com/custom:1.0.0", other: repo + ":0.1.3"},
		{name: "official image", image: "docker.io/library/caddy:2.11.10-alpine", other: CaddyImage, want: true},
		{name: "tag without version", image: repo + ":latest", other: repo + ":0.1.3"},
		{name: "no tag", image: repo, other: repo + ":0.1.3"},
		{name: "fallback to latest tag", image: repo + ":1.0.0", other: repo + ":latest"},
		{name: "no current image", other: repo + ":0.1.3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsNewerCaddyImage(tt.image, tt.other))
		})
	}
}

func TestCaddyServiceSpec(t *testing.T) {
	t.Parallel()

	const customImage = "example.com/caddy:1.2.3"
	for _, tt := range []struct {
		name       string
		opts       CaddyDeploymentOptions
		wantConfig string
		wantLabels map[string]string
	}{
		{
			name:       "defaults",
			wantConfig: DefaultCaddyConfig,
			wantLabels: map[string]string{api.LabelCaddyManaged: ""},
		},
		{
			name:       "custom image",
			opts:       CaddyDeploymentOptions{Image: customImage},
			wantConfig: DefaultCaddyConfig,
			wantLabels: map[string]string{api.LabelCaddyManaged: "", api.LabelCaddyImageCustom: ""},
		},
		{
			name:       "custom config",
			opts:       CaddyDeploymentOptions{Config: new("{\n\tdebug\n}")},
			wantConfig: "{\n\tdebug\n}",
			wantLabels: map[string]string{api.LabelCaddyManaged: "", api.LabelCaddyConfigCustom: ""},
		},
		{
			name:       "custom empty config",
			opts:       CaddyDeploymentOptions{Config: new("")},
			wantLabels: map[string]string{api.LabelCaddyManaged: "", api.LabelCaddyConfigCustom: ""},
		},
		{
			name:       "custom config matching the default is still custom",
			opts:       CaddyDeploymentOptions{Config: new(DefaultCaddyConfig)},
			wantConfig: DefaultCaddyConfig,
			wantLabels: map[string]string{api.LabelCaddyManaged: "", api.LabelCaddyConfigCustom: ""},
		},
		{
			name: "custom image and config",
			opts: CaddyDeploymentOptions{
				Image:  customImage,
				Config: new("{\n\tdebug\n}"),
			},
			wantConfig: "{\n\tdebug\n}",
			wantLabels: map[string]string{
				api.LabelCaddyManaged:      "",
				api.LabelCaddyImageCustom:  "",
				api.LabelCaddyConfigCustom: "",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := tt.opts.ServiceSpec()
			require.NoError(t, err)

			assert.Equal(t, tt.wantConfig, spec.CaddyConfig())
			assert.Equal(t, tt.wantLabels, spec.Labels)
		})
	}

	t.Run("stock image uses persistent local data without daemon access", func(t *testing.T) {
		spec, err := CaddyDeploymentOptions{}.ServiceSpec()
		require.NoError(t, err)
		assert.Equal(t, "caddy:2.11.9-alpine", spec.Container.Image)
		assert.Empty(t, spec.CaddyConfig())
		assert.Contains(t, spec.Container.VolumeMounts, api.VolumeMount{VolumeName: "data", ContainerPath: "/data"})
		for _, mount := range spec.Container.VolumeMounts {
			assert.NotEqual(t, "/run/uncloud/api", mount.ContainerPath)
		}
	})
}

func TestCaddyRejectsLegacyStorage(t *testing.T) {
	for _, image := range []string{"", "caddy:2", "example.com/custom:1"} {
		for _, config := range []string{"{\n storage uncloud\n}", "{\n\tstorage   uncloud {\n }\n}", "storage \"uncloud\"", "\"storage\" uncloud"} {
			_, err := CaddyDeploymentOptions{Image: image, Config: &config}.ServiceSpec()
			require.ErrorContains(t, err, "storage uncloud")
		}
	}
	for _, config := range []string{"# storage uncloud", "storage file_system /data", "storage redis", "storage_clean_interval 24h"} {
		_, err := CaddyDeploymentOptions{Image: "example.com/custom:1", Config: &config}.ServiceSpec()
		require.NoError(t, err)
	}
}

func TestCaddyStorageModule(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		config string
		want   string
	}{
		{name: "empty config", want: "file_system"},
		{name: "no storage option", config: "{\n\tdebug\n}", want: "file_system"},
		{name: "uncloud", config: "{\n\tstorage uncloud\n}", want: "uncloud"},
		{name: "uncloud with options", config: "{\n\tstorage uncloud {\n\t\tfoo bar\n\t}\n}", want: "uncloud"},
		{name: "spaces around", config: "{\n    storage   uncloud  \n}", want: "uncloud"},
		{name: "other module", config: "{\n\tstorage redis\n}", want: "redis"},
		{name: "explicit file system", config: "{\n\tstorage file_system /data\n}", want: "file_system"},
		{name: "commented out", config: "{\n\t# storage uncloud\n}", want: "file_system"},
		{name: "similar option", config: "{\n\tstorage_clean_interval 24h\n}", want: "file_system"},
		{name: "no module on the same line", config: "{\n\tstorage\n\tdebug\n}", want: "file_system"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, api.CaddyStorageModule(tt.config))
		})
	}
}
