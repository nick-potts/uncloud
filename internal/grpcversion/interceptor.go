// Package grpcversion checks the API protocol before dispatching operator calls.
package grpcversion

import (
	"context"

	"github.com/psviderski/uncloud/internal/version"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// Bump this for incompatible API changes. Different kits can share a development version.
	Protocol                 = "waypost-3"
	ProtocolKey              = "uncloud-protocol"
	MetadataKeyServerVersion = "uncloud-server-version"
)

// ClientProtocol supplies public metadata for both unary and streaming calls.
// Omit the old client version so release daemons also reject this kit.
type ClientProtocol struct{}

func (ClientProtocol) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{ProtocolKey: Protocol}, nil
}

func (ClientProtocol) RequireTransportSecurity() bool { return false }

func checkProtocol(ctx context.Context) error {
	values := metadata.ValueFromIncomingContext(ctx, ProtocolKey)
	if len(values) != 1 || values[0] != Protocol {
		return status.Errorf(codes.FailedPrecondition,
			"expected Uncloud protocol %q, got %q. Use uc and uncloudd from the same build", Protocol, values)
	}
	return grpc.SetHeader(ctx, metadata.Pairs(MetadataKeyServerVersion, version.String()))
}

func ServerUnaryInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := checkProtocol(ctx); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func ServerStreamInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := checkProtocol(ss.Context()); err != nil {
		return err
	}
	return handler(srv, ss)
}
