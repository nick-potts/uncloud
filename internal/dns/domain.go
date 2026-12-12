package dns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/miekg/dns"
	"github.com/moby/sys/atomicwriter"
)

// Only the operator reserves names and writes public records. Machines receive
// the resolved hostnames in the service spec, never the provider token.
type Domain struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint,omitempty"`
	Token    string `json:"token,omitempty"`
}

func Read(dir string) (Domain, error) {
	if dir == "" {
		return Domain{}, errors.New("DNS settings require an operator context")
	}
	b, err := os.ReadFile(filepath.Join(dir, "domain.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Domain{}, nil
	}
	if err != nil {
		return Domain{}, err
	}
	var d Domain
	err = json.Unmarshal(b, &d)
	return d, err
}

func (d Domain) save(dir string) error {
	path := filepath.Join(dir, "domain.json")
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return atomicwriter.WriteFile(path, b, 0o600)
}

var configured = errors.New("cluster domain already configured, unset it with 'uc dns set \"\"' or release a reservation with 'uc dns release' first")

func Set(dir, name string) error {
	current, err := Read(dir)
	if err != nil {
		return err
	}
	if name == "" {
		if current.Endpoint != "" {
			return errors.New("cluster domain is reserved in Uncloud DNS, use 'uc dns release' to release it")
		}
		if current.Name == "" {
			return nil
		}
		return os.Remove(filepath.Join(dir, "domain.json"))
	}
	if labels, ok := dns.IsDomainName(name); !ok || labels < 2 {
		return fmt.Errorf("invalid cluster domain %q: must be a valid domain name with at least two labels", name)
	}
	if current.Name != "" {
		return configured
	}
	return Domain{Name: strings.ToLower(strings.TrimSuffix(name, "."))}.save(dir)
}

func Reserve(ctx context.Context, dir, endpoint string) (string, error) {
	d, err := Read(dir)
	if err != nil {
		return "", err
	}
	if d.Name != "" {
		return "", configured
	}
	if err = post(ctx, endpoint+"/domains", "", nil, &d); err != nil {
		return "", err
	}
	if d.Name == "" || d.Token == "" {
		return "", errors.New("DNS provider returned an incomplete reservation")
	}
	d.Endpoint = endpoint
	return d.Name, d.save(dir)
}

// Release forgets the local reservation. The provider has no delete operation here.
func Release(dir string) (string, error) {
	d, err := Read(dir)
	if err != nil {
		return "", err
	}
	if d.Name == "" {
		return "", errors.New("no domain reserved")
	}
	if d.Endpoint == "" {
		return "", errors.New("cluster domain is set manually, use 'uc dns set \"\"' to unset it")
	}
	return d.Name, os.Remove(filepath.Join(dir, "domain.json"))
}
