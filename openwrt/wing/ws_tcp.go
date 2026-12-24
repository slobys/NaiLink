// SPDX-License-Identifier: AGPL-3.0-only
package dialer

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"time"

	outboundCommon "github.com/daeuniverse/outbound/common"
	proxyurl "github.com/daeuniverse/outbound/common/url"
	"github.com/daeuniverse/outbound/netproxy"
)

func routerWSTCPEnabled(link string) bool {
	// Live configurations prepend a unique name. Leave it intact for the
	// protocol constructor and never attempt to parse a composite link here.
	_, raw := outboundCommon.GetTagFromLinkLikePlaintext(link)
	if !strings.HasPrefix(raw, "vless://") || strings.Contains(raw, "->") {
		return false
	}
	u, err := proxyurl.Parse(raw)
	if err != nil {
		return false
	}
	q := u.Query()
	return q.Get("type") == "ws" && q.Get("security") == "tls"
}

// An occasional lost SYN can cost a second even on a 60 ms path. Earn
// one spare TCP attempt per eight fast connects to the same resolved
// endpoint. Bank at most two earned retries for clustered loss, still
// spending at most one per dial. No extra resolution or request replay.
const (
	wsFastConnect  = 120 * time.Millisecond
	wsRetryDelay   = 2 * wsFastConnect
	wsQuickConnect = 80 * time.Millisecond
	wsCredit       = 8
	wsCreditLimit  = 2 * wsCredit
)

var wsRetrySlots = make(chan struct{}, 4)

type routerWSTCPDialer struct {
	*defaultNetworkDialer // keeps LookupIPAddr, SO_MARK and network family
	mu                    sync.Mutex
	endpoint              netip.AddrPort
	lastFast              time.Time
	fast                  int
	lastSpare             time.Time
	quick                 int
}

func (d *routerWSTCPDialer) retryAfter(ep netip.AddrPort, now time.Time, take bool) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.endpoint != ep || d.fast < wsCredit || now.Sub(d.lastFast) > time.Minute {
		return 0
	}
	// A recent missed handshake and a consistently low baseline are
	// both required. Keep the normal wait for an untested or jittery path.
	delay := wsRetryDelay
	if d.quick >= wsCredit && !d.lastSpare.IsZero() && now.Sub(d.lastSpare) <= time.Minute {
		delay = 2 * wsQuickConnect
	}
	if take {
		d.fast -= wsCredit
		d.lastSpare = now
		d.quick = 0
	}
	return delay
}

func (d *routerWSTCPDialer) DialContext(ctx context.Context, network, addr string) (netproxy.Conn, error) {
	ep, err := netip.ParseAddrPort(addr)
	magic, parseErr := netproxy.ParseMagicNetwork(network)
	if err != nil || parseErr != nil || magic.Network != "tcp" || magic.Mptcp || d.mptcp {
		return d.defaultNetworkDialer.DialContext(ctx, network, addr)
	}
	start := time.Now()
	deadline, limited := ctx.Deadline()
	var conn netproxy.Conn
	if delay := d.retryAfter(ep, start, false); delay > 0 && (!limited || deadline.Sub(start) > wsRetryDelay+wsFastConnect) {
		conn, err = d.race(ctx, network, addr, ep, delay)
	} else {
		conn, err = d.defaultNetworkDialer.DialContext(ctx, network, addr)
	}
	now := time.Now()
	elapsed := now.Sub(start)
	d.mu.Lock()
	if err == nil && elapsed < wsFastConnect {
		if d.endpoint != ep || now.Sub(d.lastFast) > time.Minute {
			d.fast = 0
			d.quick = 0
			d.lastSpare = time.Time{}
			d.endpoint = ep
		}
		d.lastFast = now
		d.fast = min(wsCreditLimit, d.fast+1)
	}
	if d.endpoint == ep {
		if err == nil && elapsed <= wsQuickConnect {
			d.quick = min(wsCredit, d.quick+1)
		} else {
			d.quick = 0
		}
	}
	d.mu.Unlock()
	return conn, err
}

func (d *routerWSTCPDialer) race(ctx context.Context, network, addr string, ep netip.AddrPort, delay time.Duration) (netproxy.Conn, error) {
	type result struct {
		c     netproxy.Conn
		err   error
		extra bool
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	// Unbuffered handoff: a late success always has an owner to close it.
	results := make(chan result)
	dial := func(extra bool) {
		if extra {
			defer func() { <-wsRetrySlots }()
		}
		c, err := d.defaultNetworkDialer.DialContext(child, network, addr)
		select {
		case results <- result{c, err, extra}:
		case <-child.Done():
			if c != nil {
				_ = c.Close()
			}
		}
	}
	go dial(false)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	pending := 1
	var firstErr error
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-results:
			if err := ctx.Err(); err != nil {
				if r.c != nil {
					_ = r.c.Close()
				}
				return nil, err
			}
			if r.err == nil {
				return r.c, nil
			}
			if !r.extra {
				firstErr = r.err
			}
			pending--
			if pending == 0 {
				return nil, firstErr
			}
		case <-timer.C:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			select {
			case wsRetrySlots <- struct{}{}:
				if d.retryAfter(ep, time.Now(), true) == 0 {
					<-wsRetrySlots
					continue
				}
				pending++
				go dial(true)
			default:
			}
		}
	}
}
