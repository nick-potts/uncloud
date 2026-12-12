package dns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/psviderski/uncloud/pkg/api"
)

// The dns package code is based on https://github.com/acorn-io/runtime/blob/main/pkg/dns.

func (d Domain) CreateRecords(ctx context.Context, records []api.DNSRecord) ([]api.DNSRecord, error) {
	if d.Endpoint == "" {
		return nil, errors.New("cluster domain is not reserved in Uncloud DNS")
	}
	url := fmt.Sprintf("%s/domains/%s/records", d.Endpoint, d.Name)
	var created []api.DNSRecord
	for _, r := range records {
		b, err := json.Marshal(r)
		if err != nil {
			return created, err
		}
		var result api.DNSRecord
		if err := post(ctx, url, d.Token, bytes.NewReader(b), &result); err != nil {
			return created, err
		}
		created = append(created, result)
	}
	return created, nil
}

func post(ctx context.Context, url, token string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		var auth struct{ Data struct{ NoDomain bool } }
		if json.NewDecoder(resp.Body).Decode(&auth) == nil && auth.Data.NoDomain {
			return errors.New("the supplied domain failed authentication")
		}
		return errors.New("authentication failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected DNS response: %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}
