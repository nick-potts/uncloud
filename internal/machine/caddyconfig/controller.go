package caddyconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/fs"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
)

const (
	CaddyServiceName = api.CaddyServiceName
	CaddyGroup       = "uncloud"
	VerifyPath       = "/.uncloud-verify"
	// periodicReconciliationInterval is the interval at which the controller reconciles the Caddyfile
	// even if no container changes are observed.
	periodicReconciliationInterval = 30 * time.Second
)

// Controller keeps the local Caddy reverse proxy in sync with container state from the cluster store. It writes a
// Caddyfile that routes external traffic to healthy service containers across the internal network.
//
// Current Caddy deployments share one Caddyfile and one admin socket per machine. The controller must preserve a
// saved full Caddyfile when Caddy is unavailable because that file may be needed to restart or roll back a container.
// It writes a reduced bootstrap config only when no full file exists, including when an older offline file must be
// replaced. The shared layout cannot give overlapping Caddy revisions separate configurations.
type Controller struct {
	machineID     string
	caddyfilePath string
	service       *Service
	generator     *CaddyfileGenerator
	client        *CaddyAdminClient
	store         *store.Store
	certs         *exchange
	lastTLS       map[string]siteTLS
	log           *slog.Logger
	// Tests use their own group so they can exercise real file publication without the daemon's uncloud group.
	fileGroup      string
	lastBackends   []api.Replica
	lastPeers      []string
	lastCaddyCtrID string
	lastStartedAt  string
	lastGlobal     string
	lastSavedBody  string
}

func NewController(machineID string, service *Service, adminSock string, store *store.Store, node *waypost.Node) (*Controller, error) {
	configDir := service.configDir
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return nil, fmt.Errorf("create directory for Caddy configuration '%s': %w", configDir, err)
	}
	if err := fs.Chown(configDir, "", CaddyGroup); err != nil {
		return nil, fmt.Errorf("change owner of directory for Caddy configuration '%s': %w", configDir, err)
	}

	log := slog.With("component", "caddy-controller")
	client := NewCaddyAdminClient(adminSock)

	// The generator is initialised by Run() after resolving the machine name from the store.
	return &Controller{
		machineID:     machineID,
		caddyfilePath: filepath.Join(configDir, "Caddyfile"),
		service:       service,
		client:        client,
		store:         store,
		certs:         &exchange{local: machineID, store: store, node: node},
		log:           log,
		fileGroup:     CaddyGroup,
	}, nil
}

// Run reconciles on container changes and every periodicReconciliationInterval. Failed work is retried every second,
// but repeated retry failures are logged only during the periodic check.
// The periodic check also covers missed events and outstanding failures after the daemon restarts.
func (c *Controller) Run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return c.certs.serve(ctx) })
	group.Go(func() error { return c.run(ctx) })
	return group.Wait()
}

func (c *Controller) run(ctx context.Context) error {
	// Default the machine name to the machine ID so the Caddyfile header still carries a stable identifier if
	// the store lookup fails.
	machineName := c.machineID
	if m, err := c.store.GetMachine(ctx, c.machineID); err != nil {
		c.log.Error("Failed to get machine from store, Caddy configuration will use machine ID as the name.",
			"machine_id", c.machineID, "err", err)
	} else {
		machineName = m.Name
	}
	c.generator = NewCaddyfileGenerator(c.machineID, machineName, c.client, c.log)

	c.service.reconcile.Lock()
	c.service.controller = c
	c.service.reconcile.Unlock()
	defer func() {
		c.service.reconcile.Lock()
		c.service.controller = nil
		c.service.reconcile.Unlock()
	}()

	periodic := time.NewTicker(periodicReconciliationInterval)
	defer periodic.Stop()
	logFailure := true
	for {
		c.service.reconcile.Lock()
		containers, changed, err := c.store.Containers()
		if err != nil {
			c.service.reconcile.Unlock()
			return err
		}
		err = c.generateAndLoadCaddyfile(ctx, containers)
		pending := c.certs.pending
		c.service.reconcile.Unlock()
		c.service.setReconciliationResult(err)
		var retry <-chan time.Time
		if err != nil {
			if logFailure {
				c.log.Error("Failed to reconcile Caddy configuration, will retry.", "err", err)
			}
			retry = time.After(time.Second)
		} else if pending {
			retry = time.After(2 * time.Second)
		}
		logFailure = true
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-periodic.C:
		case <-retry:
			logFailure = false
		}
	}
}

func (c *Controller) ingressContainers(containers []api.Replica, serviceID string) ([]api.Replica, []string) {
	var peers []string
	healthy := make([]api.Replica, 0, len(containers))
	for _, cr := range containers {
		if cr.Hook {
			continue
		}
		if cr.ServiceName == CaddyServiceName {
			// A starting Caddy can request a certificate before its first health check.
			if cr.MachineID == c.machineID || serviceID == "" || cr.ServiceID != serviceID {
				continue
			}
			if ip := cr.IP; ip.IsValid() && cr.Accepting {
				peers = append(peers, ip.String())
			}
			continue
		}
		if cr.Healthy {
			healthy = append(healthy, cr)
		}
	}
	slices.Sort(peers)
	return healthy, slices.Compact(peers)
}

// generateAndLoadCaddyfile reconciles the shared Caddyfile for the selected local Caddy container. A full candidate
// reaches disk only after Caddy accepts it. Without an admin endpoint, the controller keeps a saved full file intact
// and writes a bootstrap config only when the file is absent or already a bootstrap.
func (c *Controller) generateAndLoadCaddyfile(ctx context.Context, containers []api.Replica) error {
	return c.reconcile(ctx, containers, nil)
}

func (c *Controller) reconcile(ctx context.Context, containers []api.Replica, drain *pb.DrainBackendRequest) error {
	caddyCtr := selectLocalCaddyContainer(containers, c.machineID)
	if c.certs != nil && (caddyCtr == nil || !caddyCtr.ShareCertificates) {
		c.generator.sites = nil
		if err := c.certs.withdraw(ctx); err != nil {
			return err
		}
	}
	if caddyCtr == nil {
		return nil
	}

	saved, readErr := os.ReadFile(c.caddyfilePath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read saved Caddyfile: %w", readErr)
	}
	if err := api.ValidateCaddyStorage(caddyCtr.Caddy); err != nil {
		return err
	}
	if err := api.ValidateCaddyStorage(string(saved)); err != nil {
		return fmt.Errorf("saved Caddyfile: %w", err)
	}
	haveSaved := readErr == nil

	healthyCtrs, peers := c.ingressContainers(containers, caddyCtr.ServiceID)
	if !caddyCtr.IP.IsValid() {
		peers = nil
	}
	if drain != nil {
		if err := checkBackend(ctx, healthyCtrs, drain); err != nil {
			return err
		}
	}
	healthyCtrs, omitted := omitDrained(healthyCtrs, string(saved), drain)
	if c.certs != nil && caddyCtr.ShareCertificates {
		sites, err := c.certs.reconcile(ctx, c.service.configDir, healthyCtrs, time.Now())
		if err != nil {
			return fmt.Errorf("reconcile HTTPS certificates: %w", err)
		}
		c.generator.sites = sites
		if drain != nil {
			ports, err := api.ParseServicePorts(drain.ReplacementPorts)
			if err != nil {
				return err
			}
			for _, p := range ports {
				if p.Protocol == api.ProtocolHTTPS && sites[p.Hostname].Wait {
					return fmt.Errorf("waiting for an HTTPS certificate for %s", p.Hostname)
				}
			}
		}
	}

	if !caddyCtr.Running || !c.client.IsAvailable() {
		if haveSaved && !isBootstrapCaddyfile(string(saved)) {
			// Caddy may need this file to restart or roll back. A hosts-only replacement could drop
			// storage or other global settings while the admin API is unavailable.
			if caddyCtr.Running {
				return fmt.Errorf("caddy admin socket unavailable, preserving saved Caddyfile")
			}
			return nil
		}

		bootstrap, err := c.generator.Generate(ctx, *caddyCtr, healthyCtrs, peers, true)
		if err != nil {
			return fmt.Errorf("generate Caddy bootstrap config: %w", err)
		}
		if err = c.writeCaddyfileIfChanged(bootstrap); err != nil {
			return fmt.Errorf("save Caddy bootstrap config: %w", err)
		}
		if caddyCtr.Running {
			return fmt.Errorf("caddy admin socket unavailable, bootstrap config saved")
		}
		return nil
	}

	if drain == nil && haveSaved &&
		caddyfileBody(string(saved)) == c.lastSavedBody &&
		!isBootstrapCaddyfile(string(saved)) &&
		c.lastCaddyCtrID == caddyCtr.ID &&
		c.lastStartedAt == caddyCtr.StartedAt &&
		c.lastGlobal == caddyCtr.Caddy &&
		maps.Equal(c.generator.sites, c.lastTLS) &&
		slices.Equal(peers, c.lastPeers) &&
		slices.Equal(healthyCtrs, c.lastBackends) {
		// No changes to the inputs that affect the generated Caddyfile, so no reload is needed.
		return nil
	}

	caddyfile, err := c.generator.Generate(ctx, *caddyCtr, healthyCtrs, peers, false)
	if err != nil {
		return fmt.Errorf("generate Caddyfile: %w", err)
	}
	if len(omitted) > 0 {
		header, body, _ := strings.Cut(caddyfile, "\n")
		caddyfile = header + "\n" + drainHeader + strings.Join(omitted, " ") + "\n" + body
	}
	if drain != nil && strings.Contains(caddyfile, "# Skipped invalid user-defined configs:") {
		return errors.New("Caddyfile skipped invalid service routes")
	}
	// Try to load the config which may fail if the config is invalid. Generally, a config can pass
	// the adaptation/validation step but still fail to load, for example, if it references resources
	// that are not available.
	adapted, err := c.client.Adapt(ctx, caddyfile)
	if err != nil {
		return fmt.Errorf("load Caddyfile: %w", err)
	}
	if err = c.client.LoadJSON(ctx, adapted); err != nil {
		return fmt.Errorf("load Caddyfile: %w", err)
	}
	if err = c.writeCaddyfileIfChanged(caddyfile); err != nil {
		return fmt.Errorf("save loaded Caddyfile: %w", err)
	}
	if drain != nil {
		persisted, err := os.ReadFile(c.caddyfilePath)
		if err != nil {
			return fmt.Errorf("read back Caddyfile: %w", err)
		}
		if !strings.HasPrefix(string(persisted), "# Caddyfile autogenerated by Uncloud ") || caddyfileBody(string(persisted)) != caddyfileBody(caddyfile) {
			return errors.New("saved Caddyfile differs from loaded route")
		}
		if err := c.client.VerifyLoaded(ctx, adapted); err != nil {
			return err
		}
	}
	c.lastBackends = healthyCtrs
	c.lastPeers = peers
	c.lastTLS = c.generator.sites
	c.lastCaddyCtrID = caddyCtr.ID
	c.lastStartedAt = caddyCtr.StartedAt
	c.lastGlobal = caddyCtr.Caddy
	c.lastSavedBody = caddyfileBody(caddyfile)
	c.log.Info("New Caddy configuration loaded into local Caddy instance.", "path", c.caddyfilePath)

	return nil
}

// isBootstrapCaddyfile distinguishes a reduced startup file from a full file that must survive Caddy outage.
// It also recognizes the older daemon's offline file. That file omitted every x-caddy block, including globals,
// so treating it as a protected full file would preserve the configuration-loss bug:
// https://github.com/psviderski/uncloud/issues/412
func isBootstrapCaddyfile(caddyfile string) bool {
	return strings.Contains(caddyfile, bootstrapMarker) || strings.Contains(caddyfile, legacyBootstrapMarker)
}

// selectLocalCaddyContainer chooses which local Caddy container supplies global Caddy config. A running container
// takes precedence over a newer stopped replacement, even if the running container is unhealthy. If two revisions
// run at once, the shared admin socket does not identify its owner, so this choice remains best effort.
func selectLocalCaddyContainer(records []api.Replica, machineID string) *api.Replica {
	var selected *api.Replica
	for _, ctr := range records {
		if ctr.MachineID != machineID || ctr.ServiceName != CaddyServiceName || ctr.Hook {
			continue
		}
		if selected == nil {
			selected = &ctr
			continue
		}
		if ctr.Running != selected.Running {
			if ctr.Running {
				selected = &ctr
			}
			continue
		}
		if ctr.Created.Compare(selected.Created) > 0 {
			selected = &ctr
		}
	}

	return selected
}

// writeCaddyfileIfChanged atomically replaces the saved Caddyfile only if its body differs from the new content.
func (c *Controller) writeCaddyfileIfChanged(caddyfile string) error {
	saved, err := os.ReadFile(c.caddyfilePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read Caddyfile '%s': %w", c.caddyfilePath, err)
	}
	if err == nil && caddyfileBody(caddyfile) == caddyfileBody(string(saved)) {
		return nil
	}

	dir := filepath.Dir(c.caddyfilePath)
	tmp, err := os.CreateTemp(dir, ".Caddyfile-*")
	if err != nil {
		return fmt.Errorf("create temporary Caddyfile: %w", err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	if err = tmp.Chmod(0o640); err != nil {
		return fmt.Errorf("set temporary Caddyfile permissions: %w", err)
	}
	if err = fs.Chown(tmp.Name(), "", c.fileGroup); err != nil {
		return fmt.Errorf("change owner of temporary Caddyfile: %w", err)
	}

	if _, err = tmp.WriteString(caddyfile); err != nil {
		return fmt.Errorf("write temporary Caddyfile: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temporary Caddyfile: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temporary Caddyfile: %w", err)
	}
	if err = os.Rename(tmp.Name(), c.caddyfilePath); err != nil {
		return fmt.Errorf("replace Caddyfile '%s': %w", c.caddyfilePath, err)
	}

	return nil
}

// caddyfileBody returns the Caddyfile content without its first line, which carries a generation timestamp that
// rotates on every regeneration.
func caddyfileBody(caddyfile string) string {
	if _, after, ok := strings.Cut(caddyfile, "\n"); ok {
		return after
	}
	return caddyfile
}
