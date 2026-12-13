package machine

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"

	"github.com/docker/docker/client"
	"github.com/psviderski/uncloud/internal/grpcversion"
)

// The local API and the Waypost operator share this handler. Readers have a separate gRPC server.
func newOperatorServer(ctx context.Context, control http.Handler, engine *client.Client) *http.Server {
	proxy := &httputil.ReverseProxy{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return engine.Dialer()(ctx)
			},
			DisableKeepAlives: true,
		},
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = "http"
			p.Out.URL.Host = client.DummyHost
			p.Out.Host = client.DummyHost
			p.Out.Header.Del(grpcversion.ProtocolKey)
		},
	}

	// Only forward operations with no Uncloud-specific checks or state changes.
	// For example, starting a container must still wait for the machine's network.
	docker := http.NewServeMux()
	docker.Handle("GET /_ping", proxy)
	version := regexp.MustCompile(`^v1\.[0-9]+$`)
	for _, route := range []string{
		"POST /{version}/containers/{id}/exec",
		"POST /{version}/exec/{id}/start",
		"POST /{version}/exec/{id}/resize",
		"GET /{version}/exec/{id}/json",
		"POST /{version}/containers/{id}/stop",
		"GET /{version}/volumes",
		"DELETE /{version}/volumes/{name}",
		"POST /{version}/images/load",
	} {
		docker.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawPath != "" || !version.MatchString(r.PathValue("version")) {
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		})
	}

	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Protocols: protocols,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor == 2 {
				control.ServeHTTP(w, r)
				return
			}
			if r.Header.Get(grpcversion.ProtocolKey) != grpcversion.Protocol {
				http.Error(w, "incompatible Uncloud protocol. Use uc and uncloudd from the same build", http.StatusBadRequest)
				return
			}
			// Shutdown skips upgraded exec streams. Close them while Waypost can still deliver EOF.
			if r.Header.Get("Upgrade") != "" {
				reqCtx, cancel := context.WithCancel(r.Context())
				defer cancel()
				defer context.AfterFunc(ctx, cancel)()
				r = r.WithContext(reqCtx)
			}
			docker.ServeHTTP(w, r)
		}),
	}
}
