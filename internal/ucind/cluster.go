package ucind

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/psviderski/uncloud/internal/machine/cluster"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	ClusterNameLabel = "ucind.cluster.name"
	ManagedLabel     = "ucind.managed"
)

type Cluster struct {
	WaypostDir string
	Name       string
	Machines   []Machine
}

type CreateClusterOptions struct {
	Machines int
	// Ports to forward from the cluster machines to the host.
	PortMap nat.PortMap
}

func (c *Cluster) PopulateMachineIDs(ctx context.Context) error {
	for i := range c.Machines {
		if c.Machines[i].ID != "" {
			continue
		}

		cli, err := c.Machines[i].Connect(ctx)
		if err != nil {
			return fmt.Errorf("connect to machine '%s': %w", c.Machines[i].Name, err)
		}
		//goland:noinspection GoDeferInLoop
		defer cli.Close()

		m, err := cli.ObservationsClient.InspectMachine(ctx, &emptypb.Empty{})
		if err != nil {
			return fmt.Errorf("inspect machine '%s': %w", c.Machines[i].Name, err)
		}
		c.Machines[i].ID = m.Machine.Id
	}

	return nil
}

func (p *Provisioner) CreateCluster(ctx context.Context, name string, opts CreateClusterOptions) (Cluster, error) {
	var c Cluster

	_, err := p.InspectCluster(ctx, name)
	if err == nil {
		return c, fmt.Errorf("cluster with name '%s' already exists", name)
	}
	if !errors.Is(err, ErrNotFound) {
		return c, fmt.Errorf("inspect cluster '%s': %w", name, err)
	}

	netOpts := network.CreateOptions{
		Labels: map[string]string{
			ClusterNameLabel: name,
			ManagedLabel:     "",
		},
	}
	// Create a Docker network with the same name as the cluster name.
	if _, err = p.dockerCli.NetworkCreate(ctx, name, netOpts); err != nil {
		return c, fmt.Errorf("create Docker network '%s': %w", name, err)
	}
	c.Name = name

	// Create machines (containers) in the created cluster network.
	for i := 1; i < opts.Machines+1; i++ {
		mopts := CreateMachineOptions{
			Name:    fmt.Sprintf("machine-%d", i),
			PortMap: opts.PortMap,
		}
		m, err := p.CreateMachine(ctx, name, mopts)
		if err != nil {
			return c, fmt.Errorf("create machine '%s': %w", mopts.Name, err)
		}

		c.Machines = append(c.Machines, m)
	}

	if len(c.Machines) == 0 {
		return c, nil
	}

	c.WaypostDir, err = cli.NewOperator(ctx, p.configPath)
	if err != nil {
		return c, err
	}
	if err = c.initCluster(ctx); err != nil {
		return c, err
	}
	if err = p.addClusterToConfig(c); err != nil {
		return c, fmt.Errorf("add cluster to Uncloud config: %w", err)
	}
	fmt.Printf("Cluster '%s' added to Uncloud config as the current context.\n", name)

	return c, nil
}

func (c *Cluster) initCluster(ctx context.Context) error {
	members := make(map[string]*pb.MachineInfo)
	for i := range c.Machines {
		m := &c.Machines[i]
		remote, err := m.Connect(ctx)
		if err != nil {
			return err
		}
		info, err := cli.Enroll(ctx, c.WaypostDir, remote, m.Name, members, cli.MachineOptions{
			MachineName: m.Name, Network: cluster.DefaultNetwork,
		})
		remote.Close()
		if err != nil {
			return fmt.Errorf("enroll %q: %w", m.Name, err)
		}
		m.ID = info.Id
		members[m.ID] = info
		fmt.Printf("Machine %q joined cluster %q\n", m.Name, c.Name)
	}
	return nil
}

func (p *Provisioner) InspectCluster(ctx context.Context, name string) (Cluster, error) {
	var c Cluster

	// Docker network name is the same as the cluster name.
	net, err := p.dockerCli.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return c, ErrNotFound
		}
		return c, fmt.Errorf("inspect Docker network '%s': %w", name, err)
	}

	if _, ok := net.Labels[ManagedLabel]; !ok {
		// The network with the cluster name exists, but it's not managed by ucind.
		return c, ErrNotFound
	}

	c.Name = name
	// Include all containers (machines) with the cluster name label.
	opts := container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", ClusterNameLabel+"="+name),
			filters.Arg("label", ManagedLabel),
		),
	}
	containers, err := p.dockerCli.ContainerList(ctx, opts)
	if err != nil {
		return c, fmt.Errorf("list Docker containers with cluster name '%s': %w", name, err)
	}
	for _, ctr := range containers {
		m := Machine{
			ClusterName:   name,
			ContainerName: ctr.Names[0],
			Name:          ctr.Labels[MachineNameLabel],
		}

		for _, port := range ctr.Ports {
			if port.PrivatePort == UncloudAPIPort {
				if ip, err := netip.ParseAddr(port.IP); err == nil {
					m.APIAddress = netip.AddrPortFrom(ip, port.PublicPort)
					break
				}
			}
		}
		if !m.APIAddress.IsValid() {
			return c, fmt.Errorf("API binding not found for container '%s'", m.ContainerName)
		}

		c.Machines = append(c.Machines, m)
	}

	if err = c.PopulateMachineIDs(ctx); err != nil {
		return c, fmt.Errorf("populate machine IDs: %w", err)
	}

	return c, nil
}

func (p *Provisioner) ListClusters(ctx context.Context) ([]Cluster, error) {
	nets, err := p.dockerCli.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("label", ManagedLabel),
		),
	})
	if err != nil {
		return nil, err
	}

	clusters := []Cluster{}
	for _, net := range nets {
		cluster, err := p.InspectCluster(ctx, net.Name)
		if err == nil {
			clusters = append(clusters, cluster)
		}
	}
	return clusters, nil
}

func (p *Provisioner) RemoveCluster(ctx context.Context, name string) error {
	if _, err := p.InspectCluster(ctx, name); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}

	// Remove all containers (machines) with the cluster name label.
	opts := container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", ClusterNameLabel+"="+name),
			filters.Arg("label", ManagedLabel),
		),
	}
	containers, err := p.dockerCli.ContainerList(ctx, opts)
	if err != nil {
		return fmt.Errorf("list Docker containers with cluster name '%s': %w", name, err)
	}
	for _, c := range containers {
		removeOpts := container.RemoveOptions{
			// Remove anonymous volumes attached to the container (typically /var/lib/docker).
			RemoveVolumes: true,
			Force:         true,
		}
		if err = p.dockerCli.ContainerRemove(ctx, c.ID, removeOpts); err != nil {
			return fmt.Errorf("remove Docker container '%s': %w", c.ID, err)
		}
	}

	if err = p.dockerCli.NetworkRemove(ctx, name); err != nil {
		return fmt.Errorf("remove Docker network '%s': %w", name, err)
	}

	if err = p.removeClusterFromConfig(name); err != nil {
		return fmt.Errorf("remove cluster from Uncloud config: %w", err)
	}
	fmt.Printf("Cluster '%s' removed from Uncloud config.\n", name)

	return nil
}
