package caddyconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/caddyserver/certmagic"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// ListCertificates reads public chains and metadata from Caddy's default /data/caddy directory.
func (s *Server) ListCertificates(ctx context.Context, _ *emptypb.Empty) (*pb.ListCertificatesResponse, error) {
	config, _, err := s.service.Caddyfile()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "read Caddy configuration: %v", err)
	}
	if err := api.ValidateCaddyStorage(config); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	resp := &pb.ListCertificatesResponse{}
	root, err := os.OpenRoot(s.service.configDir)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "open Caddy data directory: %v", err)
	}
	defer root.Close()

	const dir = "caddy/certificates"
	err = fs.WalkDir(root.FS(), dir, func(key string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if key == dir && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.Type().IsRegular() || !isCertificateKey(strings.TrimPrefix(key, "caddy/")) {
			return nil
		}
		cert, err := loadIssuedCertificate(root, key)
		if err != nil {
			slog.Warn("Failed to load issued certificate from Caddy storage.", "key", key, "err", err)
			return nil
		}
		resp.Certificates = append(resp.Certificates, cert)
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Internal, "list Caddy certificates: %v", err)
	}
	return resp, nil
}

// isCertificateKey recognizes CertMagic's certificates/<issuer>/<name>/<name>.crt layout.
func isCertificateKey(key string) bool {
	parts := strings.Split(key, "/")
	return len(parts) == 4 && parts[0] == "certificates" && parts[3] == parts[2]+".crt"
}

func loadIssuedCertificate(root *os.Root, key string) (*pb.IssuedCertificate, error) {
	chain, err := root.ReadFile(key)
	if err != nil {
		return nil, err
	}

	metaKey := strings.TrimSuffix(key, ".crt") + ".json"
	info, err := root.Lstat(metaKey)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("certificate metadata must be a regular file")
	}
	meta, err := root.ReadFile(metaKey)
	if err != nil {
		return nil, err
	}

	var resource certmagic.CertificateResource
	if err = json.Unmarshal(meta, &resource); err != nil {
		return nil, err
	}
	if len(resource.SANs) == 0 || strings.TrimSpace(resource.SANs[0]) == "" {
		return nil, fmt.Errorf("certificate metadata has no SAN")
	}

	return &pb.IssuedCertificate{
		San:        resource.SANs[0],
		Chain:      chain,
		IssuerData: resource.IssuerData,
	}, nil
}
