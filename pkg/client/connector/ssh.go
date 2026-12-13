package connector

import "fmt"

type SSHConnectorConfig struct {
	User    string
	Host    string
	Port    int
	KeyPath string

	SockPath string
}

// Destination returns the destination string that can be passed to ssh CLI in the format [user@]host.
func (cfg *SSHConnectorConfig) Destination() string {
	dst := cfg.Host
	if cfg.User != "" {
		dst = fmt.Sprintf("%s@%s", cfg.User, dst)
	}

	return dst
}
