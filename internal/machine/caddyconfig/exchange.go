package caddyconfig

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/internal/machine/store"
)

const certificateTopic = "caddy-certificates"

// The observation cache holds only hostname -> public generation ID.
// Requests on a private stream can select an advertised pair, never a path.
type exchange struct {
	node    *waypost.Node
	store   *store.Store
	local   string
	roots   *x509.CertPool
	missing map[string]time.Time
	pending bool

	mu        sync.RWMutex
	available map[string][]byte
}

func (x *exchange) withdraw(ctx context.Context) error {
	x.pending = false
	x.missing = nil
	return x.publish(ctx, nil)
}

func (x *exchange) publish(ctx context.Context, current map[string]*generation) error {
	ids := make(map[string]string, len(current))
	pairs := make(map[string][]byte, len(current))
	for name, cert := range current {
		ids[name] = cert.id
		pairs[cert.id] = cert.bundle
	}
	x.mu.Lock()
	x.available = pairs
	x.mu.Unlock()
	_, err := x.node.Replace(ctx, certificateTopic, ids)
	return err
}

func (x *exchange) serve(ctx context.Context) error {
	listener, err := x.node.ListenPeers()
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	for {
		conn, err := listener.AcceptPeer()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			continue
		}
		go x.send(conn)
	}
}

func (x *exchange) authorized(conn *waypost.PeerConn) bool {
	ids, revision := x.store.Ingress()
	return revision == conn.Revision && slices.Contains(ids, x.local) && slices.Contains(ids, conn.Name)
}

const transferTimeout = 5 * time.Second

func (x *exchange) send(conn *waypost.PeerConn) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(transferTimeout)); err != nil || !x.authorized(conn) {
		return
	}
	id, err := bufio.NewReader(conn).ReadSlice('\n')
	if err != nil {
		return
	}
	x.mu.RLock()
	pair := x.available[string(id[:len(id)-1])]
	x.mu.RUnlock()
	if pair != nil {
		conn.Write(pair)
	}
}

func (x *exchange) fetch(ctx context.Context, offer waypost.Change, now time.Time) (*generation, error) {
	conn, err := x.node.DialPeer(ctx, offer.Owner)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if conn.Name != offer.Owner || !x.authorized(conn) {
		return nil, errors.New("ingress assignment changed")
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err := fmt.Fprintln(conn, offer.Value); err != nil {
		return nil, err
	}
	const limit = 128 << 10
	data, err := io.ReadAll(io.LimitReader(conn, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("oversize certificate bundle")
	}
	cert, err := verifyGeneration(offer.Key, data, now, x.roots)
	if err != nil {
		return nil, err
	}
	if cert.id != offer.Value {
		return nil, errors.New("certificate does not match announcement")
	}
	return cert, nil
}
