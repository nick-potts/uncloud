package machine

import (
	"net/netip"
	"os"
	"testing"

	"github.com/psviderski/uncloud/api/pb"
	"github.com/stretchr/testify/require"
)

func TestPeerPreferencesAcrossRestart(t *testing.T) {
	path := StatePath(t.TempDir())
	require.NoError(t, os.WriteFile(path, []byte(`{"Network":{"Peers":[
 {"PublicKey":"abcd","Endpoint":"192.0.2.2:51820","AllEndpoints":["192.0.2.1:51820","192.0.2.2:51820"]}
 ]}}`), 0o600))
	state, err := ParseState(path)
	require.NoError(t, err)
	cfg := state.networkConfig()
	require.Empty(t, cfg.Peers)
	preferred := map[string]netip.AddrPort{"abcd": netip.MustParseAddrPort("192.0.2.2:51820")}
	require.Equal(t, preferred, cfg.Preferred)

	local := netip.MustParseAddrPort("192.0.2.3:51820")
	m := Machine{state: state}
	require.NoError(t, m.applyMachineUpdate(&pb.UpdateMachineRequest{Endpoints: []*pb.IPPort{pb.NewIPPort(local)}}))
	require.NoError(t, state.savePreferences(preferred))
	state, err = ParseState(path)
	require.NoError(t, err)
	require.Empty(t, state.Network.Peers)
	require.Equal(t, preferred, state.Network.Preferred)
	require.Equal(t, []netip.AddrPort{local}, state.Network.Endpoints)

	before, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, state.savePreferences(preferred))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))

	require.NoError(t, state.savePreferences(nil))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"Peers"`)
	require.NotContains(t, string(data), `"Preferred"`)
}
