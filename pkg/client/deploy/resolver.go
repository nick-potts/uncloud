package deploy

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/distribution/reference"
	"github.com/psviderski/uncloud/internal/secret"
	"github.com/psviderski/uncloud/pkg/api"
)

// resolve uses local defaults, including the operator’s domain for ingress ports.
func resolve(ctx context.Context, cli api.DNSClient, input api.ServiceSpec) (api.ServiceSpec, error) {
	spec := input.Clone()
	if spec.Mode == "" {
		spec.Mode = api.ServiceModeReplicated
	}
	if spec.Mode == api.ServiceModeReplicated && spec.Replicas == 0 {
		spec.Replicas = 1
	}
	if spec.Container.PullPolicy == "" {
		spec.Container.PullPolicy = api.PullPolicyMissing
	}
	if spec.Name == "" {
		name, err := generateServiceName(spec.Container.Image)
		if err != nil {
			return spec, err
		}
		spec.Name = name
	}

	// External hostnames remain accessible alongside the default service hostname.
	var domain *api.ClusterDomain
	for i, port := range spec.Ports {
		if port.Protocol != api.ProtocolHTTP && port.Protocol != api.ProtocolHTTPS {
			continue
		}
		if domain == nil {
			current, err := cli.GetDomain(ctx)
			if err != nil && !errors.Is(err, api.ErrNotFound) {
				return spec, fmt.Errorf("get cluster domain: %w", err)
			}
			domain = &current
		}
		if domain.Name == "" {
			if port.Hostname == "" {
				return spec, fmt.Errorf("cluster domain must be reserved to generate hostname for ingress port: %d/%s",
					port.ContainerPort, port.Protocol)
			}
			continue
		}
		host := spec.Name + "." + domain.Name
		if port.Hostname == "" {
			spec.Ports[i].Hostname = host
		} else if !strings.HasSuffix(port.Hostname, "."+domain.Name) {
			port.Hostname = host
			spec.Ports = append(spec.Ports, port)
		}
	}
	return spec, nil
}

func generateServiceName(image string) (string, error) {
	img, err := reference.ParseDockerRef(image)
	if err != nil {
		return "", fmt.Errorf("invalid image '%s': %w", image, err)
	}
	// Image names permit separators that DNS labels do not.
	imageName := path.Base(reference.FamiliarName(img))
	imageName = strings.NewReplacer(".", "-", "_", "-").Replace(imageName)
	suffix, err := secret.RandomAlphaNumeric(12)
	if err != nil {
		return "", fmt.Errorf("generate random suffix: %w", err)
	}
	// The generated name needs no lookup on a disconnected machine.
	imageName = imageName[:min(len(imageName), 63-len(suffix)-1)]
	return fmt.Sprintf("%s-%s", imageName, suffix), nil
}
