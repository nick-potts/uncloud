package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/psviderski/uncloud/api/pb"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/internal/dns"
	"github.com/psviderski/uncloud/internal/machine/caddyconfig"
	"github.com/psviderski/uncloud/pkg/api"
)

// GetDomain reads the operator's default. Service owners receive resolved names.
func (cli *Client) GetDomain(context.Context) (api.ClusterDomain, error) {
	if cli.operatorDir == "" {
		return api.ClusterDomain{}, api.ErrNotFound
	}
	d, err := dns.Read(cli.operatorDir)
	if err == nil && d.Name == "" {
		err = api.ErrNotFound
	}
	return api.ClusterDomain{Name: d.Name, Reserved: d.Endpoint != ""}, err
}

func (cli *Client) ReserveDomain(ctx context.Context, endpoint string) (string, error) {
	return dns.Reserve(ctx, cli.operatorDir, endpoint)
}

var ErrNoReachableMachines = errors.New("no internet-reachable machines running service containers")

// CreateIngressRecords checks public reachability from the operator, then
// sends only the verified addresses to the DNS provider.
func (cli *Client) CreateIngressRecords(ctx context.Context, serviceID string) ([]api.DNSRecord, error) {
	domain, err := dns.Read(cli.operatorDir)
	if err != nil {
		return nil, err
	}
	svc, err := cli.InspectService(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("inspect service %q: %w", serviceID, err)
	}
	owners := make(map[string]bool)
	for _, ctr := range svc.Containers {
		owners[ctr.MachineID] = true
	}
	if len(owners) == 0 {
		return nil, ErrNoReachableMachines
	}
	machines, err := cli.ListMachines(ctx, slices.Sorted(maps.Keys(owners)))
	if err != nil {
		return nil, err
	}
	reachable := make([]*pb.MachineInfo, len(machines))
	var wg sync.WaitGroup
	for i, m := range machines {
		if m.Machine.PublicIp != nil {
			wg.Go(func() {
				if verifyCaddyReachable(ctx, m.Machine) == nil {
					reachable[i] = m.Machine
				}
			})
		}
	}
	wg.Wait()
	records, err := ingressRecords(slices.DeleteFunc(reachable, func(m *pb.MachineInfo) bool { return m == nil }))
	if err != nil {
		return nil, err
	}
	return domain.CreateRecords(ctx, records)
}

func ingressRecords(machines []*pb.MachineInfo) ([]api.DNSRecord, error) {
	if len(machines) == 0 {
		return nil, ErrNoReachableMachines
	}
	v4, v6 := api.DNSRecord{Name: "*", Type: "A"}, api.DNSRecord{Name: "*", Type: "AAAA"}
	for _, m := range machines {
		ip, err := m.PublicIp.ToAddr()
		if err != nil || !ip.IsValid() {
			return nil, fmt.Errorf("invalid public IP for machine %q", m.Name)
		}
		if ip.Is4() {
			v4.Values = append(v4.Values, ip.String())
		} else {
			v6.Values = append(v6.Values, ip.String())
		}
	}
	var records []api.DNSRecord
	for _, r := range []api.DNSRecord{v4, v6} {
		if len(r.Values) > 0 {
			records = append(records, r)
		}
	}
	return records, nil
}

// verifyCaddyReachable verifies that the Caddy service is reachable on the machine by its public IP.
func verifyCaddyReachable(ctx context.Context, m *pb.MachineInfo) error {
	publicIP, _ := m.PublicIp.ToAddr()

	pw := progress.ContextWriter(ctx)
	eventID := cliprogress.MachineEventID(m.Name, publicIP.String())
	pw.Event(progress.NewEvent(eventID, progress.Working, "Querying"))

	verifyURL := getVerifyURL(publicIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verifyURL, nil)
	if err != nil {
		pw.Event(progress.NewEvent(eventID, progress.Error, err.Error()))
		return err
	}

	boff := backoff.WithContext(backoff.NewExponentialBackOff(
		backoff.WithMaxInterval(1*time.Second),
		backoff.WithMaxElapsedTime(5*time.Second),
	), ctx)
	client := &http.Client{Timeout: 3 * time.Second}
	do := func() (*http.Response, error) {
		return client.Do(req)
	}

	resp, err := backoff.RetryWithData(do, boff)
	if err != nil {
		e := unreachable(eventID)
		e.Text = fmt.Sprintf("Failed to send HTTP request: %v", err)
		pw.Event(e)

		return fmt.Errorf("send HTTP request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		e := unreachable(eventID)
		e.Text = fmt.Sprintf("Unexpected HTTP response status code: %d", resp.StatusCode)
		pw.Event(e)

		return fmt.Errorf("unexpected HTTP response status code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e := unreachable(eventID)
		e.Text = fmt.Sprintf("Failed to read HTTP response body: %v", err)
		pw.Event(e)

		return fmt.Errorf("read HTTP response body: %w", err)
	}

	// Check the response body is the machine ID to ensure the correct Caddy container is responding.
	if string(body) == m.Id {
		pw.Event(progress.NewEvent(eventID, progress.Done, "Reachable"))
		return nil
	} else {
		bodyStr := string(body)
		if len(bodyStr) > 50 {
			bodyStr = bodyStr[:50] + "..."
		}

		e := unreachable(eventID)
		e.Text = fmt.Sprintf("Unexpected HTTP response body: %s", bodyStr)
		pw.Event(e)

		return fmt.Errorf("unexpected HTTP response body: %s", bodyStr)
	}
}

func getVerifyURL(publicIP netip.Addr) string {
	httpFormattedIP := net.JoinHostPort(publicIP.String(), "")
	return fmt.Sprintf("http://%s%s", httpFormattedIP, caddyconfig.VerifyPath)
}

// unreachable creates a new Unreachable error event.
func unreachable(id string) progress.Event {
	return progress.NewEvent(
		id,
		progress.Error,
		"Unreachable (probably behind NAT or firewall)",
	)
}
