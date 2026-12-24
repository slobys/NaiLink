// SPDX-License-Identifier: AGPL-3.0-only
package dialer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	D "github.com/daeuniverse/outbound/dialer"
	"github.com/daeuniverse/outbound/netproxy"
	"github.com/daeuniverse/outbound/protocol"
	"github.com/daeuniverse/outbound/protocol/vless"
	"github.com/gorilla/websocket"
)

func readyTestNode(t *testing.T, host string, base netproxy.Dialer) *Dialer {
	t.Helper()
	raw := "test:vless://513204e8-581b-42fa-b768-a34037566c4d@" + host + "?type=ws&security=tls&host=example.com&sni=example.com&path=%2Ftest&alpn=http%2F1.1"
	dial, prop, err := D.NewNetproxyDialerFromLink(base, &D.ExtraOption{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dialer{Dialer: dial, GlobalOption: &GlobalOption{}, property: &Property{Property: *prop}, ctx: ctx, cancel: cancel}
	t.Cleanup(func() { cancel(); d.routerReady.close() })
	return d
}

func TestRouterReadyTLSLimits(t *testing.T) {
	var calls atomic.Int32
	f := wsDialFunc(func(ctx context.Context, network, addr string) (netproxy.Conn, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if newRouterReadyTLS(readyTestNode(t, "node.workers.dev:443", f)) != nil {
		t.Fatal("worker eligible")
	}
	d := readyTestNode(t, "proxy.example:443", f)
	d.AllowInsecure = true
	if newRouterReadyTLS(d) != nil {
		t.Fatal("unverified TLS eligible")
	}
	d.AllowInsecure = false
	p := newRouterReadyTLS(d)
	if p == nil {
		t.Fatal("named node not recognized")
	}
	d.routerReady = p
	p.noteSuccess("one")
	p.noteSuccess("two")
	if calls.Load() != 0 || p.active {
		t.Fatal("single hit or a mark change triggered preparation")
	}
	p.noteSuccess("two")
	for i := 0; i < 12; i++ {
		p.noteSuccess("two")
	}
	d.cancel()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		done := !p.active
		p.mu.Unlock()
		if done {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if calls.Load() != 1 || len(routerReadySlots) > 0 {
		t.Fatal("excess preparation or slot leak")
	}
}

func TestRouterReadyTLSWebSocket(t *testing.T) {
	var upgrades, fallback atomic.Int32
	done := make(chan bool, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		u := websocket.Upgrader{}
		c, err := u.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_, data, err := c.ReadMessage()
		firstOK := err == nil && r.Host == "example.com" && r.URL.Path == "/test" && r.TLS != nil && strings.HasSuffix(string(data), "fixture")
		_, next, err := c.ReadMessage()
		done <- firstOK && err == nil && string(next) == "followup"
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "example.com", RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d := readyTestNode(t, addr, wsDialFunc(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
		fallback.Add(1)
		return nil, errors.New("unexpected cold dial")
	}))
	p := newRouterReadyTLS(d)
	if p == nil {
		t.Fatal("missing transport")
	}
	d.routerReady = p
	key := (&netproxy.MagicNetwork{Network: "tcp", Mark: 123}).Encode()
	routerReadySlots <- struct{}{}
	p.socket, p.network, p.expires = c, key, time.Now().Add(time.Second)
	if p.take("tcp") != nil || upgrades.Load() != 0 {
		t.Fatal("wrong mark or premature upgrade")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := d.DialRouterHTTPS(ctx, key, "example.org:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Write([]byte("fixture")); err != nil {
		t.Fatal(err)
	}
	// The temporary Upgrade deadline must be cleared on takeover.
	time.Sleep(1300 * time.Millisecond)
	if _, err = conn.Write([]byte("followup")); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("wrong host, path, TLS or application bytes")
		}
	case <-ctx.Done():
		t.Fatal("missing upgrade")
	}
	if upgrades.Load() != 1 || fallback.Load() != 0 || p.take(key) != nil {
		t.Fatal("reused a consumed stream")
	}

	// A verified socket can be closed while idle, before the timer runs.
	// Fail the Upgrade and make sure the ordinary dialer runs exactly once.
	stale, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "example.com", RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	_ = stale.Close()
	routerReadySlots <- struct{}{}
	p.socket, p.network, p.expires = stale, key, time.Now().Add(time.Second)
	if retry, err := d.DialRouterHTTPS(ctx, key, "example.org:443"); err == nil || retry != nil {
		t.Fatal("did not surface the ordinary dialer's failure")
	}
	if upgrades.Load() != 1 || fallback.Load() != 1 || p.socket != nil || len(routerReadySlots) != 0 {
		t.Fatal("stale stream leaked or caused extra attempts")
	}
}

// A middlebox can discard an idle socket without sending a FIN or RST.
// Exercise the actual Upgrade path with a peer that accepts TLS, then stalls.
func TestRouterReadyTLSStalledUpgrade(t *testing.T) {
	var attempts, cold atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		<-release
	}))
	defer srv.Close()
	defer close(release)
	addr := srv.Listener.Addr().String()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "example.com", RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d := readyTestNode(t, addr, wsDialFunc(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
		cold.Add(1)
		return nil, errors.New("end test at cold dial")
	}))
	p := newRouterReadyTLS(d)
	d.routerReady = p
	key := (&netproxy.MagicNetwork{Network: "tcp", Mark: 123}).Encode()
	routerReadySlots <- struct{}{}
	p.socket, p.network, p.expires = c, key, time.Now().Add(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	got, err := d.DialRouterHTTPS(ctx, key, "example.org:443")
	if got != nil || err == nil || attempts.Load() != 1 || cold.Load() != 1 ||
		ctx.Err() != nil || time.Since(start) >= 2500*time.Millisecond || len(routerReadySlots) != 0 || !p.pauseUntil.After(time.Now()) {
		t.Fatalf("stuck upgrade spent %v, upgrades %d, fresh attempts %d", time.Since(start), attempts.Load(), cold.Load())
	}
	cancel()
	if conn, err := d.DialRouterHTTPS(ctx, key, "example.org:443"); conn != nil || !errors.Is(err, context.Canceled) || cold.Load() != 1 {
		t.Fatal("cancelled caller started a live retry")
	}
}

func TestRouterReadyTLSServerFirst(t *testing.T) {
	// Server-first protocols still need the VLESS address header when no
	// application data arrives. A later write must contain only the payload.
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if err := b.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var meta vless.Metadata
	meta.Network, meta.IsClient = "tcp", true
	meta.Type, meta.Hostname, meta.Port = protocol.MetadataTypeDomain, "example.org", 443
	c, err := vless.NewConn(a, meta, make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	var buf [256]byte
	n, err := b.Read(buf[:])
	if err != nil || n <= 20 || !strings.Contains(string(buf[:n]), meta.Hostname) {
		t.Fatalf("missing delayed header, size %d, err %v", n, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("response"))
		done <- err
	}()
	if n, err = b.Read(buf[:]); err != nil || string(buf[:n]) != "response" {
		t.Fatal("header sent more than once")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRouterReadyTLSExpiredAndUnverified(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	unverified := tls.Client(a, &tls.Config{ServerName: "example.com"})
	defer unverified.Close()
	once := &routerTLSOnce{c: unverified, server: "example.com:443", network: "tcp"}
	if c, err := once.DialContext(context.Background(), "tcp", once.server); c != nil || err == nil {
		t.Fatal("transport permitted an unverified stream")
	}
	p := &routerReadyTLS{parent: context.Background(), socket: unverified, network: "tcp", expires: time.Now().Add(-time.Second)}
	routerReadySlots <- struct{}{}
	if p.take("tcp") != nil {
		t.Fatal("returned an expired connection before the timer fired")
	}
	p.expire(unverified)
	p.expire(unverified)
	p.close()
	if len(routerReadySlots) != 0 || p.socket != nil || !p.pauseUntil.After(time.Now()) {
		t.Fatal("expiration failed to release exactly once or apply cooldown")
	}
}
