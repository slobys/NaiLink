// SPDX-License-Identifier: AGPL-3.0-only
package dialer

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/daeuniverse/dae/common"
	outboundCommon "github.com/daeuniverse/outbound/common"
	D "github.com/daeuniverse/outbound/dialer"
	"github.com/daeuniverse/outbound/dialer/v2ray"
	"github.com/daeuniverse/outbound/netproxy"
	"github.com/daeuniverse/outbound/protocol/vless"
	"github.com/daeuniverse/outbound/transport/ws"
)

// No background polling. Only a burst of real HTTPS connections can earn
// one short-lived, authenticated TLS socket. No Upgrade or VLESS data until
// a real client takes ownership. Slots include idle sockets.
var routerReadySlots = make(chan struct{}, 4)

// RouterHasSecureWS identifies the same verified, single-hop VLESS transport.
// DNS has its own pool and never consumes a web preconnection.
func (d *Dialer) RouterHasSecureWS() bool {
	return d != nil && d.routerReady != nil
}

type routerReadyTLS struct {
	parent           context.Context
	base             netproxy.Dialer
	server, sni      string
	config           v2ray.V2Ray
	mu               sync.Mutex
	last, pauseUntil time.Time
	active           bool
	socket           *tls.Conn
	network          string
	expires          time.Time
	timer            *time.Timer
}

func newRouterReadyTLS(d *Dialer) *routerReadyTLS {
	if d.GlobalOption == nil || d.property == nil || d.AllowInsecure || d.TlsFragment || d.Mptcp {
		return nil
	}
	v, ok := d.Dialer.(*vless.Dialer)
	if !ok {
		return nil
	}
	w, ok := v.UnwrapDialer().(*ws.Ws)
	if !ok || !routerWSTCPEnabled(d.property.Link) || common.NaiLinkWorkerLink(d.property.Link, d.property.Address) {
		return nil
	}
	_, raw := outboundCommon.GetTagFromLinkLikePlaintext(d.property.Link)
	cfg, err := v2ray.ParseVlessURL(raw)
	if err != nil || cfg.Flow != "" || cfg.AllowInsecure || cfg.TLS != "tls" || cfg.Net != "ws" || (cfg.Alpn != "" && cfg.Alpn != "http/1.1") {
		return nil
	}
	server := net.JoinHostPort(cfg.Add, cfg.Port)
	if server != d.property.Address {
		return nil
	}
	sni := cfg.SNI
	if sni == "" {
		sni = cfg.Host
	}
	if sni == "" {
		sni = cfg.Add
	}
	return &routerReadyTLS{parent: d.ctx, base: w.UnwrapDialer(), config: *cfg, server: server, sni: sni}
}

// Hand the upstream WebSocket implementation an already authenticated
// stream. This adapter cannot open a socket or send on a plaintext one.
type routerTLSOnce struct {
	mu              sync.Mutex
	c               *tls.Conn
	server, network string
}

func (o *routerTLSOnce) DialContext(ctx context.Context, network, addr string) (netproxy.Conn, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.c == nil || addr != o.server || network != o.network {
		return nil, errors.New("unavailable prepared WebSocket transport")
	}
	state := o.c.ConnectionState()
	if !state.HandshakeComplete || len(state.VerifiedChains) == 0 {
		return nil, errors.New("unverified WebSocket transport")
	}
	c := o.c
	o.c = nil
	return c, nil
}

func (p *routerReadyTLS) releaseLocked() {
	p.socket = nil
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	<-routerReadySlots
}
func (p *routerReadyTLS) expire(c *tls.Conn) {
	p.mu.Lock()
	if p.socket != c {
		p.mu.Unlock()
		return
	}
	p.releaseLocked()
	p.pauseUntil = time.Now().Add(10 * time.Second)
	p.mu.Unlock()
	_ = c.Close()
}
func (p *routerReadyTLS) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	c := p.socket
	if c != nil {
		p.releaseLocked()
	}
	p.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (p *routerReadyTLS) take(network string) *tls.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.socket == nil || p.network != network || p.parent.Err() != nil || !time.Now().Before(p.expires) {
		return nil
	}
	c := p.socket
	p.releaseLocked()
	return c
}

func (p *routerReadyTLS) noteSuccess(network string) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	burst := p.network == network && now.Sub(p.last) < 4*time.Second
	if p.socket != nil || p.active {
		return
	}
	p.last, p.network = now, network
	if !burst || now.Before(p.pauseUntil) || p.parent.Err() != nil {
		return
	}
	select {
	case routerReadySlots <- struct{}{}:
	default:
		return
	}
	p.active = true
	go p.prepare(network)
}

func (p *routerReadyTLS) prepare(network string) {
	ctx, cancel := context.WithTimeout(p.parent, 1800*time.Millisecond)
	defer cancel()
	var ready *tls.Conn
	if c, err := p.base.DialContext(ctx, network, p.server); err == nil {
		if raw, ok := c.(*net.TCPConn); ok {
			cfg := &tls.Config{ServerName: p.sni}
			if p.config.Alpn == "http/1.1" {
				cfg.NextProtos = []string{"http/1.1"}
			}
			t := tls.Client(raw, cfg)
			if t.HandshakeContext(ctx) == nil {
				ready = t
			}
		}
		if ready == nil {
			_ = c.Close()
		}
	}
	p.mu.Lock()
	p.active = false
	if ready == nil || ctx.Err() != nil {
		p.pauseUntil = time.Now().Add(10 * time.Second)
		<-routerReadySlots
		p.mu.Unlock()
		if ready != nil {
			_ = ready.Close()
		}
		return
	}
	p.socket = ready
	p.expires = time.Now().Add(2400 * time.Millisecond)
	p.timer = time.AfterFunc(2400*time.Millisecond, func() { p.expire(ready) })
	p.mu.Unlock()
}

// DialRouterHTTPS is called only for forwarded client web traffic. Health
// checks, DNS, chain transports and panel probes retain the normal dialer.
func (d *Dialer) DialRouterHTTPS(ctx context.Context, network, addr string) (netproxy.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := d.routerReady
	if p == nil {
		return d.DialContext(ctx, network, addr)
	}
	magic, err := netproxy.ParseMagicNetwork(network)
	if err != nil || magic.Network != "tcp" || magic.Mptcp {
		return d.DialContext(ctx, network, addr)
	}
	// Match the physical transport key constructed by outbound/protocol/vless.
	key := (&netproxy.MagicNetwork{Network: "tcp", Mark: magic.Mark}).Encode()
	var conn netproxy.Conn
	if t := p.take(key); t != nil {
		// TLS is complete. Do not put a second TLS layer over the sealed socket.
		cfg := p.config
		cfg.TLS = ""
		once := &routerTLSOnce{c: t, server: p.server, network: key}
		var prepared netproxy.Dialer
		prepared, _, err = cfg.Dialer(&D.ExtraOption{}, once)
		if err == nil {
			// An idle socket may have been silently forgotten. Limit just
			// the Upgrade (TLS is already done) and reserve a normal dial.
			// Never extend the caller's deadline or impose this limit on
			// established traffic. Leave already short budgets untouched.
			const upgradeLimit = 1200 * time.Millisecond
			upgrade := ctx
			if end, ok := ctx.Deadline(); !ok || time.Until(end) >= 2*upgradeLimit {
				var cancel context.CancelFunc
				upgrade, cancel = context.WithTimeout(ctx, upgradeLimit)
				defer cancel()
			}
			conn, err = prepared.DialContext(upgrade, network, addr)
		}
		if err != nil {
			_ = t.Close()
			// A stale idle socket may fail the Upgrade. No VLESS request has
			// yet been returned to the relay. Never replay application traffic.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			p.mu.Lock()
			p.pauseUntil = time.Now().Add(10 * time.Second)
			p.mu.Unlock()
			return d.DialContext(ctx, network, addr)
		}
	} else {
		conn, err = d.DialContext(ctx, network, addr)
	}
	if err == nil {
		p.noteSuccess(key)
	}
	return conn, err
}
