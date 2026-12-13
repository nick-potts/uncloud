package client

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"github.com/distribution/reference"
	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	CaddyServiceName   = api.CaddyServiceName
	CaddyImage         = "caddy:2.11.9-alpine"
	DefaultCaddyConfig = ""
)

// SetCaddyIngress signs the placement chosen by the operator. A machine's
// Docker inventory cannot grant it access to other machines' certificate keys.
func (cli *Client) SetCaddyIngress(ctx context.Context, ids []string) error {
	if cli.operatorDir == "" {
		return fmt.Errorf("changing Caddy certificate access requires the operator directory")
	}
	members, err := store.DecodeAssignments(cli.Assignments())
	if err != nil {
		return err
	}
	for _, id := range ids {
		if members[id] == nil {
			return fmt.Errorf("unknown Caddy machine %q", id)
		}
	}
	updates := make(map[string]string)
	for id, m := range members {
		m.CaddyIngress = slices.Contains(ids, id)
		data, err := proto.Marshal(m)
		if err != nil {
			return err
		}
		updates[id] = base64.StdEncoding.EncodeToString(data)
	}
	if err := waypost.Assign(ctx, cli.operatorDir, updates); err != nil {
		return fmt.Errorf("sign Caddy placement: %w", err)
	}
	visit, err := waypost.Visit(ctx, cli.operatorDir, cli.conn.entryID)
	if err != nil {
		return fmt.Errorf("publish Caddy placement: %w", err)
	}
	return visit.Close()
}

// CaddyClient provides Caddy operations over its parent Client's connection.
// The parent client owns the connection and must be used to close it.
type CaddyClient struct {
	grpc pb.CaddyClient
}

// CaddyConfigOptions controls which machine's saved Caddy configuration is retrieved.
type CaddyConfigOptions struct {
	// Machine is the machine name or ID. If empty, the configuration is retrieved from the machine the client
	// is connected to.
	Machine string
}

// Config retrieves the saved Caddy configuration from the machine selected by opts.
func (c *CaddyClient) Config(ctx context.Context, opts CaddyConfigOptions) (api.CaddyConfig, error) {
	if opts.Machine != "" {
		ctx = MachineContext(ctx, opts.Machine)
	}

	resp, err := c.grpc.GetConfig(ctx, &emptypb.Empty{})
	if err != nil {
		return api.CaddyConfig{}, fmt.Errorf("get Caddy config: %w", err)
	}
	config := api.CaddyConfig{
		Caddyfile:               resp.Caddyfile,
		LastReconciliationError: resp.LastReconciliationError,
	}
	if resp.ModifiedAt != nil {
		if err := resp.ModifiedAt.CheckValid(); err != nil {
			return api.CaddyConfig{}, fmt.Errorf("invalid Caddy config modification timestamp: %w", err)
		}
		config.ModifiedAt = resp.ModifiedAt.AsTime()
	}

	return config, nil
}

// CaddyDeploymentOptions configures a Caddy reverse proxy deployment.
// The zero value deploys CaddyImage with DefaultCaddyConfig to all machines.
type CaddyDeploymentOptions struct {
	// Image defaults to CaddyImage. A non-empty value is marked as custom.
	// Custom images must include curl and start Caddy with /etc/caddy/Caddyfile.
	Image string
	// Config is the global Caddyfile. Nil means DefaultCaddyConfig. Any other value, even empty, is marked as custom.
	Config    *string
	Placement api.Placement
}

// ConfigOrDefault returns the global Caddyfile of the deployment.
func (o CaddyDeploymentOptions) ConfigOrDefault() string {
	if o.Config != nil {
		return *o.Config
	}
	return DefaultCaddyConfig
}

// ServiceSpec builds the managed Caddy service specification.
// The service is deployed in global mode to all machines in the cluster or the machines set in the placement.
func (opts CaddyDeploymentOptions) ServiceSpec() (api.ServiceSpec, error) {
	image := opts.Image
	if image == "" {
		image = CaddyImage
	}
	config := opts.ConfigOrDefault()
	if err := api.ValidateCaddyStorage(config); err != nil {
		return api.ServiceSpec{}, err
	}

	spec := api.ServiceSpec{
		Container: api.ContainerSpec{
			Env: map[string]string{
				"CADDY_ADMIN": "unix//run/caddy/admin.sock",
			},
			Healthcheck: &api.HealthcheckSpec{
				Test: []string{
					"CMD",
					"curl", "-fsS",
					"-o", "/dev/null",
					"--unix-socket", "/run/caddy/admin.sock",
					"http://localhost/config/",
				},
				Interval:      30 * time.Second,
				Timeout:       5 * time.Second,
				Retries:       3,
				StartPeriod:   10 * time.Second,
				StartInterval: 1 * time.Second,
			},
			Image: image,
			VolumeMounts: []api.VolumeMount{
				{
					VolumeName:    "data",
					ContainerPath: "/etc/caddy",
					ReadOnly:      true,
				},
				{
					// Keep local TLS assets persistent while Caddy uses the default file system storage.
					VolumeName:    "data",
					ContainerPath: "/data",
				},
				{
					VolumeName:    "run",
					ContainerPath: "/run/caddy",
				},
			},
		},
		Mode:      api.ServiceModeGlobal,
		Name:      CaddyServiceName,
		Placement: opts.Placement,
		Ports: []api.PortSpec{
			{
				PublishedPort: 80,
				ContainerPort: 80,
				Protocol:      api.ProtocolTCP,
				Mode:          api.PortModeHost,
			},
			{
				PublishedPort: 443,
				ContainerPort: 443,
				Protocol:      api.ProtocolTCP,
				Mode:          api.PortModeHost,
			},
			// Needed for HTTP/3 (QUIC)
			{
				PublishedPort: 443,
				ContainerPort: 443,
				Protocol:      api.ProtocolUDP,
				Mode:          api.PortModeHost,
			},
		},
		Volumes: []api.VolumeSpec{
			{
				Name: "data",
				Type: api.VolumeTypeBind,
				BindOptions: &api.BindOptions{
					HostPath: "{{.DataDir}}/caddy",
				},
			},
			{
				Name: "run",
				Type: api.VolumeTypeBind,
				BindOptions: &api.BindOptions{
					HostPath:       "/run/uncloud/caddy",
					CreateHostPath: true,
				},
			},
		},
	}

	if config != "" {
		spec.Caddy = &api.CaddySpec{
			Config: config,
		}
	}

	spec.Labels = map[string]string{api.LabelCaddyManaged: ""}
	if opts.Image != "" {
		spec.Labels[api.LabelCaddyImageCustom] = ""
	}
	if opts.Config != nil {
		spec.Labels[api.LabelCaddyConfigCustom] = ""
	}

	return spec, nil
}

// IsNewerCaddyImage returns whether the image is a newer version of CaddyImage than the other image.
// It returns false if any of the images isn't a version of CaddyImage.
func IsNewerCaddyImage(image, other string) bool {
	version, otherVersion := caddyImageVersion(image), caddyImageVersion(other)
	return version != nil && otherVersion != nil && version.GreaterThan(otherVersion)
}

// caddyImageVersion returns the version in the image tag if the image is a version of CaddyImage, or nil otherwise.
func caddyImageVersion(image string) *semver.Version {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil || named.Name() != "docker.io/library/caddy" {
		return nil
	}
	tagged, ok := named.(reference.Tagged)
	if !ok {
		return nil
	}
	version, err := semver.NewVersion(strings.TrimSuffix(tagged.Tag(), "-alpine"))
	if err != nil {
		return nil
	}

	return version
}
