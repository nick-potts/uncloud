package client

import (
	"context"
	"errors"

	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/protobuf/types/known/emptypb"
)

// CaddyListCertificatesOptions controls which machine's certificate storage is queried.
type CaddyListCertificatesOptions struct {
	// Machine is the machine name or ID. If empty, the machine the client is connected to is used.
	Machine string
}

// ListCertificates inspects one machine’s local certificate files. It returns readable certificates
// alongside parsing errors. It does not check trust or whether Caddy serves them.
func (c *CaddyClient) ListCertificates(ctx context.Context, opts CaddyListCertificatesOptions) ([]api.IssuedCertificate, error) {
	if opts.Machine != "" {
		ctx = MachineContext(ctx, opts.Machine)
	}
	resp, err := c.grpc.ListCertificates(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}

	var certs []api.IssuedCertificate
	var errs []error
	for _, p := range resp.Certificates {
		if cert, err := api.IssuedCertificateFromProto(p); err != nil {
			errs = append(errs, err)
		} else {
			certs = append(certs, cert)
		}
	}

	return certs, errors.Join(errs...)
}
