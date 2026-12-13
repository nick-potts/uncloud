package caddyconfig

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/pkg/api"
)

type siteTLS struct {
	File         string
	Wait         bool
	Automate     bool
	RenewalRatio float64
}

const initialGrace = 10 * time.Minute

func issuance(name string, rank int, best *generation, managed bool, since, now time.Time) siteTLS {
	// Give the first issuer five minutes. Even the last backup can try within ten.
	if best == nil {
		return siteTLS{Wait: now.Sub(since) < initialGrace-initialGrace/time.Duration(rank+1)}
	}

	// For a 90-day certificate, try with 30, 15, then 10 days left. A split
	// can cause another order, but a missing issuer won't strand the site.
	window := 3 * (rank + 1)
	if managed {
		// Loading the same leaf manually on demotion can make Caddy evict it.
		if rank == 0 {
			return siteTLS{}
		}
		return siteTLS{RenewalRatio: 1 / float64(window)}
	}
	lifetime := best.leaf.NotAfter.Sub(best.leaf.NotBefore)
	return siteTLS{
		File:     "/data/" + best.path(name),
		Automate: best.leaf.NotAfter.Sub(now) <= lifetime/time.Duration(window),
	}
}

func (x *exchange) reconcile(ctx context.Context, dir string, containers []api.Replica, now time.Time) (map[string]siteTLS, error) {
	ids, _ := x.store.Ingress()
	_, hosts := httpUpstreamsFromPorts(containers)
	x.pending = false
	if len(hosts) == 0 {
		return nil, x.withdraw(ctx)
	}
	if !slices.Contains(ids, x.local) {
		// Docker and the signed directory arrive independently. Keep the last
		// config until the grant arrives instead of starting another order.
		if err := x.withdraw(ctx); err != nil {
			return nil, err
		}
		return nil, errors.New("waiting for signed Caddy placement")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	view, err := x.node.Changes(ctx, certificateTopic, nil)
	if err != nil {
		return nil, err
	}
	offers := map[string][]waypost.Change{}
	for _, o := range view.Changes {
		if o.Owner != x.local && slices.Contains(ids, o.Owner) && !strings.ContainsAny(o.Value, "\r\n") {
			offers[o.Key] = append(offers[o.Key], o)
		}
	}
	// Bound all peer reads together. An offline peer must not hold up local routing.
	fetchCtx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	current := map[string]*generation{}
	missing := map[string]time.Time{}
	sites := map[string]siteTLS{}
	for host := range hosts {
		name := certificateName(host)
		if name == "" {
			continue
		}
		best, managed := localGeneration(root, name, now, x.roots)
		for _, offer := range offers[name] {
			if best != nil && offer.Value <= best.id {
				continue
			}
			cert, err := x.fetch(fetchCtx, offer, now)
			if err != nil {
				slog.Debug("Could not fetch certificate from ingress.", "host", name, "machine", offer.Owner, "err", err)
				continue
			}
			if err := cert.save(root, name); err != nil {
				return nil, fmt.Errorf("save certificate for %s: %w", name, err)
			}
			best, managed = cert, false
		}

		if best != nil {
			current[name] = best
		} else {
			since := cmp.Or(x.missing[name], now)
			missing[name] = since
			// Only the first certificate needs a quick scan. Renewals have days.
			x.pending = x.pending || now.Sub(since) < initialGrace
		}
		sites[host] = issuance(name, issuerRank(name, x.local, ids), best, managed, missing[name], now)
	}
	x.missing = missing
	return sites, x.publish(ctx, current)
}
