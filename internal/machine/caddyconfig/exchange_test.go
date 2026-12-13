package caddyconfig

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/internal/testwaypost"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testIngress(id string) *pb.MachineInfo {
	return &pb.MachineInfo{Id: id, Name: id, CaddyIngress: true, Network: &pb.NetworkConfig{
		Subnet:       pb.NewIPPrefix(netip.MustParsePrefix("10.210.0.0/24")),
		ManagementIp: pb.NewIP(netip.MustParseAddr("10.210.0.1")), PublicKey: make([]byte, pb.KeyLen),
	}}
}

// Exercise the same signed assignment, cached announcements and private
// streams that two daemons use. No Caddy or public ACME service is needed.
func TestPrivateCertificateTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := testIngress("a"), testIngress("b")
	a.CaddyIngress = false
	first, second := store.New(), store.New()
	pair := testwaypost.Connect(t, ctx, a, b, first, second)
	ca := newTestAuthority(t)
	follower := &exchange{node: pair.Nodes["a"], local: "a", store: first, roots: ca.roots}
	owner := &exchange{node: pair.Nodes["b"], local: "b", store: second, roots: ca.roots}
	ownerDir, copyDir := t.TempDir(), t.TempDir()
	done := make(chan error, 1)
	go func() { done <- owner.serve(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })

	cert := ca.issue(t, certNow.Add(30*24*time.Hour))
	writeManagedCertificate(t, ownerDir, cert)
	hosts := []api.Replica{newContainerRecordWithPorts("web", "10.210.0.2", []string{"demo.test:8080/https"}, "b")}
	_, err := follower.reconcile(ctx, copyDir, hosts, certNow)
	require.ErrorContains(t, err, "waiting for signed Caddy placement")
	_, err = owner.reconcile(ctx, ownerDir, hosts, certNow)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		view, err := follower.node.Changes(ctx, certificateTopic, nil)
		require.NoError(check, err)
		require.Len(check, view.Changes, 1)
		require.Equal(check, cert.id, view.Changes[0].Value)
		require.Equal(check, testHost, view.Changes[0].Key)
	}, 5*time.Second, 20*time.Millisecond)

	// A regular worker knows the public ID and can dial a machine. It still
	// cannot fetch the private bytes, even if it skips the client-side check.
	conn, err := follower.node.DialPeer(ctx, "b")
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	_, _ = fmt.Fprintln(conn, cert.id)
	data, err := io.ReadAll(conn)
	require.False(t, os.IsTimeout(err))
	require.Empty(t, data)
	conn.Close()

	a.CaddyIngress = true
	assignment, err := proto.Marshal(a)
	require.NoError(t, err)
	require.NoError(t, waypost.Assign(ctx, pair.Admin, map[string]string{"a": base64.StdEncoding.EncodeToString(assignment)}))
	visit, err := waypost.Visit(ctx, pair.Admin, "a")
	require.NoError(t, err)
	require.NoError(t, visit.Close())
	require.Eventually(t, func() bool {
		aIDs, r1 := first.Ingress()
		bIDs, r2 := second.Ingress()
		return len(aIDs) == 2 && len(bIDs) == 2 && r1 == r2
	}, 4*time.Second, 10*time.Millisecond)
	policy, err := follower.reconcile(ctx, copyDir, hosts, certNow)
	require.NoError(t, err)
	require.Equal(t, siteTLS{File: "/data/" + cert.path(testHost)}, policy[testHost])
	saved, err := os.ReadFile(filepath.Join(copyDir, cert.path(testHost)))
	require.NoError(t, err)
	require.True(t, string(saved) == string(cert.bundle))

	// An offline issuer keeps its rank. The backup takes over on the first
	// regular scan with 15 days or less remaining.
	require.Equal(t, 90*24*time.Hour, cert.leaf.NotAfter.Sub(cert.leaf.NotBefore))
	window := cert.leaf.NotAfter.Add(-15 * 24 * time.Hour)
	for _, tick := range []time.Time{window.Add(-time.Second), window.Add(periodicReconciliationInterval)} {
		policy, err = follower.reconcile(ctx, copyDir, hosts, tick)
		require.NoError(t, err)
		require.Equal(t, !tick.Before(window), policy[testHost].Automate)
		require.Equal(t, "/data/"+cert.path(testHost), policy[testHost].File)
	}

	// Removing the issuer during its renewal window changes who automates.
	// Rebuild state from disk as a restarted daemon would.
	pair.Remove("b")
	require.Eventually(t, func() bool { ids, _ := first.Ingress(); return len(ids) == 1 }, time.Second, 10*time.Millisecond)
	restarted := &exchange{node: pair.Nodes["a"], local: "a", store: first, roots: ca.roots}
	policy, err = restarted.reconcile(ctx, copyDir, hosts, certNow.Add(periodicReconciliationInterval))
	require.NoError(t, err)
	require.Equal(t, siteTLS{File: "/data/" + cert.path(testHost), Automate: true}, policy[testHost])
	generator := NewCaddyfileGenerator("a", "alpha", nil, nil)
	generator.sites = policy
	file, err := generator.Generate(ctx, api.Replica{}, hosts, nil, false)
	require.NoError(t, err)
	require.Contains(t, file, "tls force_automate")
	require.Equal(t, 2, strings.Count(file, policy[testHost].File))
	require.NotContains(t, file, "PRIVATE KEY")
}
