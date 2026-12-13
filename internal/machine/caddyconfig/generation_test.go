package caddyconfig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testHost = "demo.test"

var certNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestIssuerSuccession(t *testing.T) {
	name := certificateName("Demo.TEST.")
	require.Equal(t, testHost, name)
	for _, other := range []string{"", "../demo.test", "app/test.org", "demo.test..", "*.example.org", "127.0.0.1", "home.internal"} {
		require.Empty(t, certificateName(other), other)
	}
	// Removing b promotes a. Every survivor sees the same order, independent of delivery.
	for i, id := range []string{"b", "a", "c"} {
		require.Equal(t, i, issuerRank(name, id, []string{"a", "b", "c"}))
		require.Equal(t, i, issuerRank(name, id, []string{"c", "b", "a"}))
		if i > 0 {
			require.Equal(t, i-1, issuerRank(name, id, []string{"c", "a"}))
		}
	}
}

func TestIssuanceWindows(t *testing.T) {
	primary := issuance(testHost, 0, nil, false, certNow, certNow)
	backup := issuance(testHost, 1, nil, false, certNow, certNow)
	require.False(t, primary.Wait)
	require.True(t, backup.Wait)
	backup = issuance(testHost, 1, nil, false, certNow, certNow.Add(5*time.Minute))
	require.False(t, backup.Wait)

	cert := &generation{leaf: &x509.Certificate{NotBefore: certNow, NotAfter: certNow.Add(90 * 24 * time.Hour)}}
	for rank, days := range []int{30, 15, 10} {
		due := cert.leaf.NotAfter.Add(-time.Duration(days) * 24 * time.Hour)
		policy := issuance(testHost, rank, cert, false, time.Time{}, due.Add(-time.Second))
		require.False(t, policy.Automate)
		policy = issuance(testHost, rank, cert, false, time.Time{}, due)
		require.True(t, policy.Automate)
		require.NotEmpty(t, policy.File, "continue serving the existing pair during renewal")
	}
	demoted := issuance(testHost, 1, cert, true, time.Time{}, certNow)
	require.Empty(t, demoted.File)
	require.Equal(t, 1.0/6, demoted.RenewalRatio)
}

func TestWholeCertificate(t *testing.T) {
	ca := newTestAuthority(t)
	first := ca.issue(t, certNow.Add(24*time.Hour))
	second := ca.issue(t, certNow.Add(48*time.Hour))
	other := newTestAuthority(t)
	chain, _, _ := bytes.Cut(first.bundle, []byte("-----BEGIN PRIVATE KEY"))
	_, key, _ := bytes.Cut(second.bundle, []byte("-----END CERTIFICATE-----"))
	for _, tc := range []struct {
		host  string
		data  []byte
		roots *x509.CertPool
		now   time.Time
	}{
		{testHost, bytes.Join([][]byte{chain, key}, nil), ca.roots, certNow},
		{"other.test", first.bundle, ca.roots, certNow},
		{testHost, first.bundle, other.roots, certNow},
		{testHost, first.bundle, ca.roots, first.leaf.NotAfter.Add(time.Second)},
		{testHost, first.bundle, ca.roots, first.leaf.NotBefore.Add(-time.Second)},
	} {
		_, err := verifyGeneration(tc.host, tc.data, tc.now, tc.roots)
		require.Error(t, err)
	}
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, first.save(root, testHost))
	require.NoError(t, second.save(root, testHost))
	info, err := root.Stat(second.path(testHost))
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	best, managed := localGeneration(root, testHost, certNow, ca.roots)
	require.False(t, managed)
	require.Equal(t, second.id, best.id)
	// A partial write or damaged newest file cannot hide the previous generation.
	require.NoError(t, root.WriteFile(sharedDir+"/"+testHost+"/.pending", []byte("partial"), 0o600))
	require.NoError(t, root.WriteFile(second.path(testHost), chain, 0o600))
	best, _ = localGeneration(root, testHost, certNow, ca.roots)
	require.Equal(t, first.id, best.id)
	// Never follow a symlink outside Caddy's private directory.
	require.NoError(t, root.Remove(second.path(testHost)))
	outside := filepath.Join(t.TempDir(), "other.pem")
	require.NoError(t, os.WriteFile(outside, second.bundle, 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root.Name(), second.path(testHost))))
	best, _ = localGeneration(root, testHost, certNow, ca.roots)
	require.Equal(t, first.id, best.id)

	// A symlink within the data directory must not redirect private writes either.
	require.NoError(t, root.Mkdir("public", 0o755))
	require.NoError(t, root.Symlink("../public", sharedDir+"/next.test"))
	require.Error(t, second.save(root, "next.test"))
	files, err := fs.ReadDir(root.FS(), "public")
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestPartitionWinnersConverge(t *testing.T) {
	ca := newTestAuthority(t)
	end := certNow.Add(24 * time.Hour)
	a, b := ca.issue(t, end), ca.issue(t, end)
	for _, side := range []struct{ local, peer *generation }{{a, b}, {b, a}} {
		root, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		defer root.Close()
		writeManagedCertificate(t, root.Name(), side.local)
		require.NoError(t, side.peer.save(root, testHost))
		best, managed := localGeneration(root, testHost, certNow, ca.roots)
		require.Equal(t, max(a.id, b.id), best.id)
		require.Equal(t, best.id == side.local.id, managed)
	}
}

func writeManagedCertificate(t *testing.T, dir string, cert *generation) {
	t.Helper()
	path := filepath.Join(dir, "caddy", "certificates", "issuer", testHost, testHost)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	leaf, key := pem.Decode(cert.bundle)
	require.NoError(t, os.WriteFile(path+".crt", pem.EncodeToMemory(leaf), 0o600))
	require.NoError(t, os.WriteFile(path+".key", key, 0o600))
}

type testAuthority struct {
	ca    *x509.Certificate
	key   ed25519.PrivateKey
	roots *x509.CertPool
}

func newTestAuthority(t *testing.T) testAuthority {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: certNow.AddDate(-1, 0, 0), NotAfter: certNow.AddDate(1, 0, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	require.NoError(t, err)
	ca, err = x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return testAuthority{ca, key, roots}
}

func (a testAuthority) issue(t *testing.T, end time.Time) *generation {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{testHost}, NotBefore: certNow.Add(-60 * 24 * time.Hour), NotAfter: end}
	der, err := x509.CreateCertificate(rand.Reader, leaf, a.ca, pub, a.key)
	require.NoError(t, err)
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	private, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	data = append(data, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})...)
	cert, err := verifyGeneration(testHost, data, certNow, a.roots)
	require.NoError(t, err)
	return cert
}
