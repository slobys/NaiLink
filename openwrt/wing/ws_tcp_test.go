// SPDX-License-Identifier: AGPL-3.0-only
package dialer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/daeuniverse/outbound/netproxy"
)

type wsDialFunc func(context.Context, string, string) (netproxy.Conn, error)

func (f wsDialFunc) DialContext(ctx context.Context, n, a string) (netproxy.Conn, error) {
	return f(ctx, n, a)
}
func wsTestDial(f wsDialFunc) *routerWSTCPDialer {
	return &routerWSTCPDialer{defaultNetworkDialer: &defaultNetworkDialer{Dialer: f}}
}

const wsTestIP = "192.0.2.7:443"

func TestRouterWSRetryFastPathAndScope(t *testing.T) {
	var calls atomic.Int32
	d := wsTestDial(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
		calls.Add(1)
		x, y := net.Pipe()
		_ = y.Close()
		return x, nil
	})
	for i := 0; i < wsCredit+2; i++ {
		c, err := d.DialContext(context.Background(), "tcp", wsTestIP)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	ep := netip.MustParseAddrPort(wsTestIP)
	if calls.Load() != wsCredit+2 || d.retryAfter(ep, time.Now(), false) != wsRetryDelay || d.retryAfter(ep, time.Now().Add(2*time.Minute), false) != 0 || d.retryAfter(netip.MustParseAddrPort("192.0.2.8:443"), time.Now(), false) != 0 {
		t.Fatal("bad credit or endpoint")
	}
	for _, v := range []struct {
		query string
		base  netproxy.Dialer
		want  bool
	}{
		{"type=ws&security=tls", d.defaultNetworkDialer, true},
		{"type=tcp&security=tls", d.defaultNetworkDialer, false},
		{"type=ws&security=tls", d, false},
		{"type=ws&security=none", d.defaultNetworkDialer, false},
	} {
		_, out, err := routerProtocolOptions("vless://fixture@"+wsTestIP+"?"+v.query, v.base, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, wrapped := out.(*routerWSTCPDialer)
		if v.want && !wrapped || !v.want && out != v.base {
			t.Fatal("unexpected wrapper", v.query)
		}
	}
}

// A healthy endpoint can hit two lost SYNs close together. Replay TCP timing
// only. A fast spare is a test assumption, not a guarantee about the network.
func TestRouterWSRetryClusteredSYNs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fast, spares int
	}{
		{"not-earned", wsCredit - 1, 0},
		{"single", 2*wsCredit - 1, 1},
		{"pair", 2 * wsCredit, 2},
		{"capped", 10 * wsCredit, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const normal = 55 * time.Millisecond
				const late = 1075 * time.Millisecond
				var calls atomic.Int32
				var slow atomic.Bool
				d := wsTestDial(func(ctx context.Context, n, addr string) (netproxy.Conn, error) {
					calls.Add(1)
					wait := normal
					if slow.Swap(false) {
						wait = late
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
						x, y := net.Pipe()
						_ = y.Close()
						return x, nil
					}
				})
				connect := func(want time.Duration) {
					t.Helper()
					start := time.Now()
					c, err := d.DialContext(context.Background(), "tcp", wsTestIP)
					if err != nil {
						t.Fatal(err)
					}
					_ = c.Close()
					synctest.Wait()
					if got := time.Since(start); got != want {
						t.Fatalf("TCP dial took %v, want %v", got, want)
					}
				}
				for range tc.fast {
					connect(normal)
				}
				for i := range 3 {
					slow.Store(true)
					if i < tc.spares {
						connect(wsRetryDelay + normal)
					} else {
						connect(late)
					}
				}
				if got := int(calls.Load()); got != tc.fast+3+tc.spares {
					t.Fatalf("unexpected dial count %d", got)
				}
			})
		})
	}
}

// Only shorten the wait on a recently demonstrated low-latency path.
func TestRouterWSRetryLatencyHistory(t *testing.T) {
	for _, tc := range []struct {
		name        string
		last, delay time.Duration
	}{
		{"consistent", 55 * time.Millisecond, 160 * time.Millisecond},
		{"jitter", 95 * time.Millisecond, 240 * time.Millisecond},
		{"slowed", 180 * time.Millisecond, 240 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const normal = 55 * time.Millisecond
				var calls atomic.Int32
				d := wsTestDial(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
					wait := normal
					switch calls.Add(1) {
					case wsCredit:
						wait = tc.last
					case wsCredit + 2:
						wait = time.Second + normal
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
						c, p := net.Pipe()
						_ = p.Close()
						return c, nil
					}
				})
				// Simulate a previously spent spare on the same endpoint.
				d.endpoint = netip.MustParseAddrPort(wsTestIP)
				d.lastFast, d.lastSpare = time.Now(), time.Now()
				for i := 0; i < wsCredit+2; i++ {
					start := time.Now()
					c, err := d.DialContext(context.Background(), "tcp", wsTestIP)
					if err != nil {
						t.Fatal(err)
					}
					_ = c.Close()
					synctest.Wait()
					want := normal
					if i == wsCredit-1 {
						want = tc.last
					}
					if i == wsCredit+1 {
						want = tc.delay + normal
					}
					if got := time.Since(start); got != want {
						t.Fatalf("dial %d took %v, want %v", i, got, want)
					}
				}
				if calls.Load() != wsCredit+3 {
					t.Fatal("unexpected spare count", calls.Load())
				}
			})
		})
	}
}

func TestRouterWSRetryHistoryExpires(t *testing.T) {
	now := time.Now()
	ep := netip.MustParseAddrPort(wsTestIP)
	d := &routerWSTCPDialer{endpoint: ep, lastFast: now, fast: wsCredit, quick: wsCredit, lastSpare: now.Add(-time.Minute - time.Millisecond)}
	if d.retryAfter(ep, now, false) != wsRetryDelay {
		t.Fatal("stale spare accelerated a healthy path")
	}
	d.lastSpare = now
	if d.retryAfter(ep, now, true) != 2*wsQuickConnect || d.quick != 0 || d.retryAfter(ep, now, true) != 0 {
		t.Fatal("accelerated path did not spend its credit exactly once")
	}
}

func TestRouterWSRetryNamedRuntimeLink(t *testing.T) {
	// The live config prepends a unique name. The panel probe uses the raw URI.
	const link = "test-node:vless://fixture@example.org:443?type=ws&security=tls#test"
	base := &defaultNetworkDialer{}
	got, out, err := routerProtocolOptions(link, base, time.Second)
	w, ok := out.(*routerWSTCPDialer)
	if err != nil || got != link || !ok || w.defaultNetworkDialer != base {
		t.Fatalf("named runtime link was not preserved and wrapped: %T, %v", out, err)
	}
	if routerWSTCPEnabled(link+"->"+link) || routerWSTCPEnabled("other:trojan://fixture@example.org?type=ws&security=tls") {
		t.Fatal("unexpected retry on a composite or non-VLESS link")
	}
}

func TestRouterWSRetryConcurrentBudget(t *testing.T) {
	d := &routerWSTCPDialer{endpoint: netip.MustParseAddrPort(wsTestIP), lastFast: time.Now(), fast: wsCredit}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d.retryAfter(d.endpoint, time.Now(), true) != 0 {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 || d.fast != 0 {
		t.Fatal("parallel dials spent the same credit twice")
	}
}

func TestRouterWSRetryRejectsUnresolvedAndMPTCP(t *testing.T) {
	var calls int
	d := wsTestDial(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
		calls++
		x, y := net.Pipe()
		_ = y.Close()
		return x, nil
	})
	for _, addr := range []string{"example.org:443", wsTestIP} {
		d.mptcp = addr == wsTestIP
		c, err := d.DialContext(context.Background(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	if calls != 2 || d.fast != 0 {
		t.Fatal("ineligible endpoint earned credit")
	}
}

func TestRouterWSRetrySlowHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	loser, peer := net.Pipe()
	defer peer.Close()
	win, other := net.Pipe()
	defer other.Close()
	d := wsTestDial(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
		magic, err := netproxy.ParseMagicNetwork(n)
		if err != nil || magic.Mark != 123 || a != wsTestIP {
			t.Error("changed address or mark")
		}
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return loser, nil
		}
		return win, nil
	})
	d.mark = 123
	ep := netip.MustParseAddrPort(wsTestIP)
	d.endpoint, d.lastFast, d.fast = ep, time.Now(), wsCredit
	c, err := d.race(ctx, "tcp", wsTestIP, ep, 10*time.Millisecond)
	if err != nil || c != win || calls.Load() != 2 || d.retryAfter(ep, time.Now(), false) != 0 {
		t.Fatal("missing fallback or credit not consumed", err)
	}
	_ = c.Close()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err = peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal("late connection leaked", err)
	}
}
func TestRouterWSRetryFailureAndCancel(t *testing.T) {
	failed := errors.New("first failed")
	ep := netip.MustParseAddrPort(wsTestIP)
	for _, mode := range []string{"both", "cancel", "second-fails"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var calls atomic.Int32
			ready := make(chan struct{})
			d := wsTestDial(func(ctx context.Context, n, a string) (netproxy.Conn, error) {
				if calls.Add(1) == 1 {
					select {
					case <-ready:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					if mode == "second-fails" {
						x, y := net.Pipe()
						_ = y.Close()
						return x, nil
					}
					return nil, failed
				}
				if mode == "cancel" {
					cancel()
				}
				close(ready)
				return nil, errors.New("extra failed")
			})
			d.endpoint, d.lastFast, d.fast = ep, time.Now(), wsCredit
			c, err := d.race(ctx, "tcp", wsTestIP, ep, 12*time.Millisecond)
			if mode == "both" && !errors.Is(err, failed) || mode == "cancel" && !errors.Is(err, context.Canceled) || mode == "second-fails" && err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
			if c != nil {
				_ = c.Close()
			}
		})
	}
}
