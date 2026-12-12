package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
)

func TestFreshServiceUsesNoNetwork(t *testing.T) {
	for _, image := range []string{"busybox:1.37", "registry.example:5000/org/demo_v2.api:v1", strings.Repeat("a", 70)} {
		input := api.ServiceSpec{Container: api.ContainerSpec{Image: image}}
		spec, err := resolve(t.Context(), nil, input)
		require.NoError(t, err)
		require.NoError(t, api.ValidateServiceName(spec.Name))
		require.Regexp(t, "-[a-z0-9]{12}$", spec.Name)
		require.Empty(t, input.Name)
	}
}

type domainLookup struct {
	Client
	calls int
}

func (c *domainLookup) GetDomain(context.Context) (api.ClusterDomain, error) {
	c.calls++
	return api.ClusterDomain{Name: "example.test"}, nil
}

func TestIngressExpandsEachPortOnce(t *testing.T) {
	cli := new(domainLookup)
	input := api.ServiceSpec{Name: "web", Ports: []api.PortSpec{
		{Protocol: api.ProtocolHTTP, ContainerPort: 80},
		{Protocol: api.ProtocolHTTPS, Hostname: "external.test", ContainerPort: 443},
	}}
	spec, err := resolve(t.Context(), cli, input)
	require.NoError(t, err)
	require.Equal(t, 1, cli.calls)
	require.Equal(t, []string{"http://web.example.test → :80", "https://external.test → :443", "https://web.example.test → :443"}, spec.Endpoints())
	require.Empty(t, input.Ports[0].Hostname)
}
