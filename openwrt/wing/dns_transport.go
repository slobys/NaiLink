// SPDX-License-Identifier: AGPL-3.0-only
package control

import (
	"context"
	"net"
	"time"

	"github.com/daeuniverse/outbound/netproxy"
)

// Some encrypted streams serialize Close behind a read lock. Interrupt the
// read before closing so HTTP/TLS cancellation cannot wait for server data.
type routerDNSStreamConn struct{ net.Conn }

func (c *routerDNSStreamConn) Close() error {
	_ = c.Conn.SetDeadline(time.Now())
	return c.Conn.Close()
}

// Serialize only connection creation, leaving established pipelines concurrent.
// A burst of first-page queries should share a socket, not all dial and discard.
func (p *connPool) routerGet(ctx context.Context) (*pipelinedConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return nil, net.ErrClosed
	}
	if len(p.conns) > 0 {
		conn := p.conns[p.index.Add(1)%uint32(len(p.conns))]
		select {
		case <-conn.closed:
		default:
			if len(p.conns) >= p.maxConns || conn.pendingCount.Load() < connPoolScaleUpPendingThreshold {
				p.mu.RUnlock()
				return conn, nil
			}
		}
	}
	p.mu.RUnlock()
	if p.routerWSWaiters != nil {
		p.routerWSWaiters.Add(1)
		defer p.routerWSWaiters.Add(-1)
	}
	select {
	case p.dialGate <- struct{}{}:
		defer func() { <-p.dialGate }()
	case <-p.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, net.ErrClosed
	}
	p.pruneClosedLocked()
	if len(p.conns) > 0 {
		conn := p.conns[p.index.Add(1)%uint32(len(p.conns))]
		if len(p.conns) >= p.maxConns || conn.pendingCount.Load() < connPoolScaleUpPendingThreshold {
			p.mu.Unlock()
			return conn, nil
		}
	}
	coldWS := len(p.conns) == 0 && p.routerWSWaiters != nil
	p.mu.Unlock()
	dial := p.dialer
	if coldWS {
		dial = p.routerDialDNSBurst
	}
	raw, err := dial(ctx)
	if err != nil {
		if raw != nil {
			_ = raw.SetDeadline(time.Now())
			_ = raw.Close()
		}
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		_ = raw.SetDeadline(time.Now())
		_ = raw.Close()
		return nil, err
	}
	conn := newPipelinedConn(raw)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		conn.Close()
		return nil, net.ErrClosed
	}
	p.conns = append(p.conns, conn)
	p.mu.Unlock()
	return conn, nil
}

// A single slow TLS/WS handshake otherwise blocks every lookup behind the
// cold dial gate. At most one spare across the process, with a cooldown.
// Only establish the tunnel here. The winning pipeline issues the DNS query.
var routerDNSDialSpare = make(chan struct{}, 1)

func (p *connPool) routerDialDNSBurst(ctx context.Context) (netproxy.Conn, error) {
	return p.routerDialDelayed(ctx, 550*time.Millisecond, routerDNSDialSpare)
}

func (p *connPool) routerDialDelayed(ctx context.Context, delay time.Duration, spare chan struct{}) (netproxy.Conn, error) {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn netproxy.Conn
		err  error
	}
	results := make(chan result)
	dial := func() {
		c, err := p.dialer(child)
		if err == nil {
			select {
			case results <- result{conn: c}:
				return
			case <-child.Done():
			}
		}
		if c != nil {
			_ = c.SetDeadline(time.Now())
			_ = c.Close()
		}
		if err != nil {
			select {
			case results <- result{err: err}:
			case <-child.Done():
			}
		}
	}
	go dial()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	pending := 1
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.done:
			return nil, net.ErrClosed
		case r := <-results:
			pending--
			if r.err == nil || pending == 0 {
				return r.conn, r.err
			}
		case <-timer.C:
			if p.routerWSWaiters.Load() < 2 || ctx.Err() != nil {
				continue
			}
			select {
			case spare <- struct{}{}:
				pending++
				go func() {
					dial()
					time.AfterFunc(5*time.Second, func() { <-spare })
				}()
			default:
			}
		}
	}
}

func (p *connPool) routerClose() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	close(p.done)
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	// Socket cleanup must not hold the pool mutex while interrupting I/O.
	for _, conn := range conns {
		conn.Close()
	}
	return nil
}

// Wait for an already-running callback before a borrowed socket can be reused.
// This prevents a late cancellation from setting a deadline on the next query.
func routerDNSInterruptOnCancel(ctx context.Context, conn interface{ SetDeadline(time.Time) error }) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); _ = conn.SetDeadline(time.Now()) })
	return func() {
		if !stop() {
			<-done
		}
	}
}
