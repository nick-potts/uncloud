package caddyconfig

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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

// ListCertificates reports the public chains held locally, including copies from other ingresses.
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

	for _, dir := range []string{"caddy/certificates", sharedDir} {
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
			if !entry.Type().IsRegular() {
				return nil
			}
			var cert *pb.IssuedCertificate
			if dir == sharedDir {
				name, file, ok := strings.Cut(strings.TrimPrefix(key, sharedDir+"/"), "/")
				if !ok || certificateName(name) == "" || strings.Contains(file, "/") || !strings.HasSuffix(file, ".pem") {
					return nil
				}
				cert = &pb.IssuedCertificate{San: name}
				cert.Chain, err = publicChain(root, key)
			} else if isCertificateKey(strings.TrimPrefix(key, "caddy/")) {
				cert, err = loadIssuedCertificate(root, key)
			} else {
				return nil
			}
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
	}
	return resp, nil
}

// A peer PEM also holds a private key. Build the response from decoded
// public certificates so the original bytes never cross the read API.
func publicChain(root *os.Root, path string) ([]byte, error) {
	data, err := readCertificateFile(root, path)
	if err != nil {
		return nil, err
	}
	var chain bytes.Buffer
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, err
		}
		pem.Encode(&chain, &pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})
	}
	if chain.Len() == 0 {
		return nil, errors.New("empty certificate chain")
	}
	return chain.Bytes(), nil
}

// isCertificateKey recognizes CertMagic's certificates/<issuer>/<name>/<name>.crt layout.
func isCertificateKey(key string) bool {
	parts := strings.Split(key, "/")
	return len(parts) == 4 && parts[0] == "certificates" && parts[3] == parts[2]+".crt"
}

func loadIssuedCertificate(root *os.Root, key string) (*pb.IssuedCertificate, error) {
	chain, err := publicChain(root, key)
	if err != nil {
		return nil, err
	}

	metaKey := strings.TrimSuffix(key, ".crt") + ".json"
	meta, err := readCertificateFile(root, metaKey)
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
