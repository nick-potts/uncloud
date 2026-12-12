package ucind

import (
	"fmt"

	"github.com/psviderski/uncloud/internal/cli/config"
	"github.com/psviderski/uncloud/internal/machine/cluster"
)

func (p *Provisioner) addClusterToConfig(c Cluster) error {
	cfg, err := config.NewFromFile(p.configPath)
	if err != nil {
		return fmt.Errorf("read Uncloud config: %w", err)
	}

	if _, ok := cfg.Contexts[c.Name]; ok {
		return fmt.Errorf("cluster context '%s' already exists", c.Name)
	}

	clusterCfg := &config.Context{
		Name:        c.Name,
		WaypostDir:  c.WaypostDir,
		Network:     cluster.DefaultNetwork.String(),
		Connections: make([]config.MachineConnection, len(c.Machines)),
	}
	for i, m := range c.Machines {
		clusterCfg.Connections[i] = config.MachineConnection{
			TCP:       &m.APIAddress,
			MachineID: m.ID,
		}
	}

	cfg.Contexts[c.Name] = clusterCfg
	cfg.CurrentContext = c.Name

	if err = cfg.Save(); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

func (p *Provisioner) removeClusterFromConfig(name string) error {
	cfg, err := config.NewFromFile(p.configPath)
	if err != nil {
		return fmt.Errorf("read Uncloud config: %w", err)
	}

	if _, ok := cfg.Contexts[name]; !ok {
		return nil
	}

	delete(cfg.Contexts, name)

	if cfg.CurrentContext == name {
		cfg.CurrentContext = ""
	}
	if _, ok := cfg.Contexts["default"]; ok {
		cfg.CurrentContext = "default"
	}

	if err = cfg.Save(); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}
