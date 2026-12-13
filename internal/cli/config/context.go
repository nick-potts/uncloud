package config

type Context struct {
	Network     string              `yaml:"network,omitempty"`
	WaypostDir  string              `yaml:"waypost_dir,omitempty"`
	Entry       string              `yaml:"entry,omitempty"`
	Name        string              `yaml:"-"`
	Connections []MachineConnection `yaml:"connections,omitempty"`
}
