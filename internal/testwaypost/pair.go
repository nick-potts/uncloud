// Package testwaypost builds local views and starts real disposable Rust nodes.
package testwaypost

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/store"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func View(t testing.TB, data map[string][]api.Replica) *store.Store {
	t.Helper()
	members := map[string]*pb.MachineInfo{}
	contents := map[string][]byte{}
	for id, containers := range data {
		members[id] = &pb.MachineInfo{Id: id, Name: "node-" + id}
		encoded, err := json.Marshal(containers)
		require.NoError(t, err)
		contents[id] = encoded
	}
	s := store.New()
	s.Restore(members, contents)
	return s
}

type Pair struct {
	Admin  string
	Nodes  map[string]*waypost.Node
	Remove func(string)
}

// Connect starts two independent owners with an operator directory.
func Connect(t *testing.T, ctx context.Context, first, second *pb.MachineInfo, a, b *store.Store) Pair {
	t.Helper()
	bin := os.Getenv("UNCLOUD_TEST_WAYPOST")
	if bin == "" {
		t.Skip("set UNCLOUD_TEST_WAYPOST to run process tests")
	}
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
	admin := t.TempDir()
	pair := Pair{Admin: admin, Nodes: map[string]*waypost.Node{}}
	_, err := waypost.Key(ctx, admin)
	require.NoError(t, err)
	dirs := map[string]string{}
	var invite []byte
	for _, m := range []*pb.MachineInfo{first, second} {
		dir := t.TempDir()
		dirs[m.Id] = dir
		key, err := waypost.Key(ctx, dir)
		require.NoError(t, err)
		sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		data, err := proto.Marshal(m)
		require.NoError(t, err)
		invite, err = waypost.Admit(ctx, admin, m.Id, key, sock.LocalAddr().String(), base64.StdEncoding.EncodeToString(data))
		require.NoError(t, err)
		require.NoError(t, sock.Close())
	}
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 2)
	for id, s := range map[string]*store.Store{first.Id: a, second.Id: b} {
		dir := dirs[id]
		require.NoError(t, os.WriteFile(filepath.Join(dir, "invite"), invite, 0o600))
		cmd := exec.Command(bin, "serve", dir)
		cmd.Stderr = os.Stderr
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		socket := filepath.Join(dir, "node.sock")
		require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 5*time.Second, 10*time.Millisecond)
		pair.Nodes[id] = waypost.Open(socket)
		assigned, err := s.Attach(ctx, pair.Nodes[id])
		require.NoError(t, err)
		require.Equal(t, id, assigned.Id)
		go func() { done <- s.Follow(run) }()
	}
	t.Cleanup(func() { cancel(); <-done; <-done })
	pair.Remove = func(id string) {
		survivor := first.Id
		if survivor == id {
			survivor = second.Id
		}
		_, err := waypost.Remove(ctx, admin, id)
		require.NoError(t, err)
		v, err := waypost.Visit(ctx, admin, survivor)
		require.NoError(t, err)
		require.NoError(t, v.Close())
	}
	return pair
}
