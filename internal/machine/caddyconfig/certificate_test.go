package caddyconfig

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestListSharedCertificatesExcludesPrivateKey(t *testing.T) {
	storage := newCertificateStorage(t)
	root, err := os.OpenRoot(storage.server.service.configDir)
	require.NoError(t, err)
	defer root.Close()
	cert := newTestAuthority(t).issue(t, certNow.Add(time.Hour))
	require.NoError(t, cert.save(root, testHost))
	response, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, response.Certificates, 1)
	item := response.Certificates[0]
	require.Equal(t, testHost, item.San)
	require.Equal(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.leaf.Raw}), item.Chain)
	require.Empty(t, item.IssuerData)

	// Even a combined PEM placed under a managed .crt name must be safe to list.
	storage.add(t, certmagic.StorageKeys.SiteCert("local", testHost), cert.bundle, []string{testHost}, nil)
	response, err = storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, response.Certificates, 2)
	require.Equal(t, item.Chain, response.Certificates[0].Chain)
}

func TestServerListCertificates(t *testing.T) {
	for _, sans := range [][]string{
		{"app.example.com"}, {"*.example.com"}, {"192.0.2.1"}, {"www.example.com", "example.com"},
	} {
		t.Run(sans[0], func(t *testing.T) {
			bundle, _, _ := certificateFixture(t, &x509.Certificate{
				DNSNames:    []string{"example.com", "www.example.com"},
				IPAddresses: []net.IP{net.ParseIP("192.0.2.1")},
				NotAfter:    time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			})
			key := certmagic.StorageKeys.SiteCert("local", sans[0])
			storage := newCertificateStorage(t)
			raw := json.RawMessage(`{"unknown_issuer_field":true}`)
			storage.add(t, key, bundle, sans, raw)
			for _, name := range []string{
				"certificates/local/app.crt", "certificates/local/app/wrong.crt",
				"certificates/local/app/app.crt/extra.crt", "pki/authorities/local/root.crt", "ocsp/certificate",
			} {
				storage.add(t, name, bundle, sans, raw)
			}

			resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
			require.NoError(t, err)
			require.Len(t, resp.Certificates, 1)
			cert := resp.Certificates[0]
			assert.Equal(t, sans[0], cert.San)
			assert.Equal(t, bundle, cert.Chain, "PEM must be returned unchanged")
			assert.Equal(t, []byte(raw), cert.IssuerData)
		})
	}
}

func TestServerListCertificates_PreservesIssuerData(t *testing.T) {
	bundle, _, _ := certificateFixture(t, &x509.Certificate{})
	for _, raw := range []string{
		"", "null", `{"url":"https://ca/cert/1","ca":"https://ca/directory"}`,
		`{"url":"https://ca/cert/1","ca":"https://ca/directory","renewal_info":{"_selectedTime":"invalid"}}`,
		`"provider-record"`, "[1,2,3]",
	} {
		t.Run(raw, func(t *testing.T) {
			storage := newCertificateStorage(t)
			storage.add(t, "certificates/custom/app/app.crt", bundle, []string{"app"}, json.RawMessage(raw))

			resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
			require.NoError(t, err)
			require.Len(t, resp.Certificates, 1)
			assert.Equal(t, raw, string(resp.Certificates[0].IssuerData))
		})
	}
}

func TestServerListCertificates_OrderingAndDuplicates(t *testing.T) {
	bundle, _, _ := certificateFixture(t, &x509.Certificate{})
	storage := newCertificateStorage(t)
	storage.add(t, certmagic.StorageKeys.SiteCert("z-issuer", "a.example.com"), bundle, []string{"a.example.com"}, nil)
	storage.add(t, certmagic.StorageKeys.SiteCert("a-issuer", "z.example.com"), bundle, []string{"z.example.com"}, nil)
	storage.add(t, certmagic.StorageKeys.SiteCert("b-issuer", "z.example.com"), bundle, []string{"z.example.com"}, nil)

	resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, resp.Certificates, 3)
	certs := resp.Certificates
	assert.Equal(t, []string{"z.example.com", "z.example.com", "a.example.com"},
		[]string{certs[0].San, certs[1].San, certs[2].San})
	for _, cert := range certs {
		assert.Equal(t, bundle, cert.Chain)
	}
}

func TestServerListCertificates_SkipsUnreadableEntries(t *testing.T) {
	bundle, _, _ := certificateFixture(t, &x509.Certificate{})
	const badKey = "certificates/local/bad/bad.crt"
	for _, tt := range []struct {
		name, extension, content string
	}{
		{"missing chain", ".crt", ""},
		{"missing metadata", ".json", ""},
		{"symlink to key", ".crt", "symlink"},
		{"metadata symlink", ".json", "symlink"},
		{"invalid JSON", ".json", "{"},
		{"missing SAN", ".json", `{}`},
		{"empty first SAN", ".json", `{"sans":["","app"]}`},
		{"blank first SAN", ".json", `{"sans":[" "]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storage := newCertificateStorage(t)
			storage.add(t, badKey, bundle, []string{"bad"}, nil)
			storage.add(t, "certificates/local/good/good.crt", bundle, []string{"good"}, nil)
			path := filepath.Join(storage.dir, strings.TrimSuffix(badKey, ".crt")+tt.extension)
			require.NoError(t, os.Remove(path))
			switch tt.content {
			case "symlink":
				require.NoError(t, os.Symlink("bad.key", path))
			case "":
			default:
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			}

			resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
			require.NoError(t, err)
			require.Len(t, resp.Certificates, 1)
			assert.Equal(t, "good", resp.Certificates[0].San)
		})
	}

	t.Run("all entries unreadable", func(t *testing.T) {
		storage := newCertificateStorage(t)
		storage.add(t, badKey, bundle, nil, nil)
		resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
		require.NoError(t, err)
		assert.Empty(t, resp.Certificates)
	})
}

func TestServerListCertificates_RefusesLegacyInventory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte("{\n storage uncloud\n}"), 0o600))
	_, err := NewServer(NewService(dir), nil).ListCertificates(t.Context(), &emptypb.Empty{})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.ErrorContains(t, err, "storage uncloud")
}

func TestServerListCertificates_ListErrors(t *testing.T) {
	storage := newCertificateStorage(t)
	resp, err := storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.Empty(t, resp.Certificates)
	require.NoError(t, os.WriteFile(storage.dir, nil, 0o600))
	_, err = storage.server.ListCertificates(t.Context(), &emptypb.Empty{})
	assert.Equal(t, codes.Internal, status.Code(err))
}

type certificateStorage struct {
	server *Server
	dir    string
}

func newCertificateStorage(t *testing.T) certificateStorage {
	dir := t.TempDir()
	return certificateStorage{NewServer(NewService(dir), nil), filepath.Join(dir, "caddy")}
}

func (s certificateStorage) add(t *testing.T, key string, bundle []byte, sans []string, issuerData json.RawMessage) {
	t.Helper()
	meta, err := json.Marshal(certmagic.CertificateResource{SANs: sans, IssuerData: issuerData})
	require.NoError(t, err)
	path := filepath.Join(s.dir, key)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, bundle, 0o600))
	base := strings.TrimSuffix(path, ".crt")
	require.NoError(t, os.WriteFile(base+".json", meta, 0o600))
	require.NoError(t, os.WriteFile(base+".key", []byte("private"), 0o600))
}

func certificateFixture(t *testing.T, template *x509.Certificate) ([]byte, *x509.Certificate, *x509.Certificate) {
	t.Helper()
	publicKey, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:  time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, publicKey, key)
	require.NoError(t, err)
	root, err = x509.ParseCertificate(rootDER)
	require.NoError(t, err)
	template.SerialNumber = big.NewInt(2)
	template.NotBefore = root.NotBefore
	if template.NotAfter.IsZero() {
		template.NotAfter = root.NotAfter
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, template, root, publicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(leafDER)
	require.NoError(t, err)
	bundle := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})...)
	return bundle, leaf, root
}
