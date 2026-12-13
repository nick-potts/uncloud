package machine

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/psviderski/uncloud/internal/grpcversion"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOperatorDockerRoutes(t *testing.T) {
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get(grpcversion.ProtocolKey))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer docker.Close()
	engine, err := client.NewClientWithOpts(client.WithHost("tcp://" + docker.Listener.Addr().String()))
	require.NoError(t, err)
	defer engine.Close()
	api := newOperatorServer(t.Context(), http.NotFoundHandler(), engine)

	for _, tt := range []struct {
		method, path, protocol string
		status                 int
	}{
		{"HEAD", "/_ping", grpcversion.Protocol, http.StatusNoContent},
		{"GET", "/v1.48/volumes", grpcversion.Protocol, http.StatusNoContent},
		{"POST", "/v1.48/containers/app/stop", grpcversion.Protocol, http.StatusNoContent},
		{"GET", "/v1.48/volumes", "waypost-2", http.StatusBadRequest},
		{"POST", "/v1.48/containers/app/start", grpcversion.Protocol, http.StatusNotFound},
		{"DELETE", "/v1.48/images/app", grpcversion.Protocol, http.StatusNotFound},
		{"POST", "/v1.48/volumes/create", grpcversion.Protocol, http.StatusMethodNotAllowed},
		{"GET", "/other/volumes", grpcversion.Protocol, http.StatusNotFound},
		{"DELETE", "/v1.48/volumes/a%2Fb", grpcversion.Protocol, http.StatusNotFound},
	} {
		t.Run(tt.method+" "+tt.path+" "+tt.protocol, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, nil)
			r.Header.Set(grpcversion.ProtocolKey, tt.protocol)
			w := httptest.NewRecorder()
			api.Handler.ServeHTTP(w, r)
			require.Equal(t, tt.status, w.Code)
		})
	}
}
