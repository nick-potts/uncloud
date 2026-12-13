package ucind

import (
	"errors"

	"github.com/docker/docker/client"
)

var ErrNotFound = errors.New("not found")

type Provisioner struct {
	dockerCli  *client.Client
	configPath string
}

func NewProvisioner(cli *client.Client, configPath string) *Provisioner {
	return &Provisioner{
		dockerCli:  cli,
		configPath: configPath,
	}
}
