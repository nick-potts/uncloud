package caddyconfig

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/miekg/dns"
)

// Only exact DNS names from generated HTTPS routes take part. Caddy keeps
// handling IP addresses, internal names, wildcards and custom sites itself.
func certificateName(host string) string {
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	labels, ok := dns.IsDomainName(name)
	if !ok || labels < 2 || name != certmagic.StorageKeys.Safe(name) || net.ParseIP(name) != nil || !certmagic.SubjectQualifiesForPublicCert(name) {
		return ""
	}
	return name
}

// Rendezvous hashing preserves the order of the survivors when a machine
// leaves. A lost connection changes neither the membership nor the rank.
func issuerRank(name, local string, members []string) int {
	score := func(id string) [32]byte { return sha256.Sum256([]byte(name + "\x00" + id)) }
	mine := score(local)
	rank := 0
	for _, id := range members {
		other := score(id)
		if bytes.Compare(other[:], mine[:]) > 0 {
			rank++
		}
	}
	return rank
}

type generation struct {
	id     string
	leaf   *x509.Certificate
	bundle []byte
}

// Caddy writes keys and chains separately. Accept only a matching, trusted
// pair for this one site. Re-encode just that pair, never the ACME account.
func verifyGeneration(name string, data []byte, now time.Time, roots *x509.CertPool) (*generation, error) {
	pair, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	if len(leaf.DNSNames) != 1 || !strings.EqualFold(name, leaf.DNSNames[0]) || len(leaf.IPAddresses) != 0 {
		return nil, errors.New("expected a certificate for one DNS name")
	}
	intermediates := x509.NewCertPool()
	var buf bytes.Buffer
	for i, der := range pair.Certificate {
		if i != 0 {
			cert, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, err
			}
			intermediates.AddCert(cert)
		}
		pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, CurrentTime: now, Roots: roots, Intermediates: intermediates}); err != nil {
		return nil, err
	}
	// Prefer the longest usable lifetime. A public digest breaks ties after
	// concurrent orders without trusting a publisher's clock or arrival order.
	id := fmt.Sprintf("%016x-%x", leaf.NotAfter.Unix(), sha256.Sum256(buf.Bytes()))
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		return nil, err
	}
	pem.Encode(&buf, &pem.Block{Type: "PRIVATE KEY", Bytes: key})
	return &generation{id: id, leaf: leaf, bundle: buf.Bytes()}, nil
}

const sharedDir = "shared-certificates"

func (g *generation) path(name string) string {
	return sharedDir + "/" + name + "/" + g.id + ".pem"
}

// A single, immutable PEM keeps the previous Caddyfile usable across a
// failed reload or daemon restart. Caddy accepts the same file for both inputs.
func (g *generation) save(root *os.Root, name string) error {
	dir := sharedDir + "/" + name
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, path := range []string{sharedDir, dir} {
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a certificate directory", path)
		}
	}

	// After a power loss a peer can send the file again. Never expose a partial pair.
	tmp := dir + "/.pending-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(g.bundle)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, g.path(name))
}

func readCertificateFile(root *os.Root, path string) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return root.ReadFile(path)
}

// A partial local write or unreadable copy can be retried on the next scan.
// Check managed certificates first so we don't load the same leaf twice.
func localGeneration(root *os.Root, name string, now time.Time, roots *x509.CertPool) (best *generation, managed bool) {
	issued, _ := fs.Glob(root.FS(), "caddy/certificates/*/"+name+"/"+name+".crt")
	copies, _ := fs.Glob(root.FS(), sharedDir+"/"+name+"/*.pem")
	for _, file := range append(issued, copies...) {
		native := strings.HasSuffix(file, ".crt")
		data, err := readCertificateFile(root, file)
		if err != nil {
			continue
		}
		if native {
			key, err := readCertificateFile(root, strings.TrimSuffix(file, ".crt")+".key")
			if err != nil {
				continue
			}
			data = append(append(data, '\n'), key...)
		}
		cert, err := verifyGeneration(name, data, now, roots)
		if err != nil || !native && file != cert.path(name) {
			continue
		}
		if best == nil || cert.id > best.id {
			best, managed = cert, native
		}
	}
	return best, managed
}
