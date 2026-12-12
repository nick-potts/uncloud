package store

import (
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
)

func TestRestoreUnchangedAssignments(t *testing.T) {
	s := New()
	s.restore(map[string]*pb.MachineInfo{"one": {Id: "one", CaddyIngress: true}}, nil, 1)
	_, machines, err := s.Machines()
	require.NoError(t, err)
	_, containers, err := s.Containers()
	require.NoError(t, err)

	s.restore(map[string]*pb.MachineInfo{"one": {Id: "one", CaddyIngress: true}}, nil, 2)
	ids, revision := s.Ingress()
	require.Equal(t, []string{"one"}, ids)
	require.Equal(t, uint64(2), revision)
	select {
	case <-machines:
		t.Fatal("unchanged assignments woke machine watchers")
	case <-containers:
		t.Fatal("unchanged assignments woke container watchers")
	default:
	}

	s.Restore(nil, nil)
	for _, changed := range []<-chan struct{}{machines, containers} {
		select {
		case <-changed:
		default:
			t.Fatal("machine removal did not wake watchers")
		}
	}
}
