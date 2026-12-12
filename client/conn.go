// Package client provides clients for the Uncloud API.
// TODO: migrate pkg/client to this package (breaks all open PRs that change pkg/client).
package client

import (
	"slices"

	"github.com/psviderski/uncloud/internal/grpcversion"
	"google.golang.org/grpc"
)

// NewConn adds the Uncloud protocol to every Uncloud API call.
func NewConn(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, slices.Concat(opts, []grpc.DialOption{
		grpc.WithPerRPCCredentials(grpcversion.ClientProtocol{}),
	})...)
}
