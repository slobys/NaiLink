// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	dns "github.com/miekg/dns"
)

func TestRouterVideoDNSHandoff(t *testing.T) {
	now := time.Now()
	q := new(dns.Msg).SetQuestion("RR3---sn-example.googlevideo.com.", dns.TypeAAAA)
	a := new(dns.Msg).SetReply(q)
	a.Answer = []dns.RR{
		&dns.CNAME{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 20}, Target: "rr3.sn-example.googlevideo.com."},
		&dns.AAAA{Hdr: dns.RR_Header{Name: "rr3.sn-example.googlevideo.com.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 300}, AAAA: net.ParseIP("2607:f8b0:4004:13::3")},
	}
	var cache videoDNSNames
	cache.observe(q, a, now)
	cache.observe(q, a, now)
	if got := cache.fresh(now); !slices.Equal(got, []string{"rr3---sn-example.googlevideo.com."}) {
		t.Fatalf("wrong question or duplicate: %v", got)
	}
	if len(cache.fresh(now.Add(20*time.Second))) != 0 {
		t.Fatal("alias expiry ignored")
	}
	for _, mutate := range []func(*dns.Msg){
		func(m *dns.Msg) { m.Truncated = true },
		func(m *dns.Msg) { m.Id++ },
		func(m *dns.Msg) { m.Rcode = dns.RcodeNameError },
		func(m *dns.Msg) { m.Answer = nil },
		func(m *dns.Msg) { m.Answer[1].Header().Ttl = 0 },
		func(m *dns.Msg) { m.Answer[1].(*dns.AAAA).AAAA = net.ParseIP("fd00::1") },
	} {
		var invalid videoDNSNames
		b := a.Copy()
		mutate(b)
		invalid.observe(q, b, now)
		if len(invalid.fresh(now)) != 0 {
			t.Fatal("invalid answer became a warm-up target")
		}
	}
}

func TestRouterVideoDNSRecentShortTTL(t *testing.T) {
	now := time.Now()
	observe := func(v *videoDNSNames, host string, ttl uint32, at time.Time) {
		q := new(dns.Msg).SetQuestion(host, dns.TypeAAAA)
		a := new(dns.Msg).SetReply(q)
		a.Answer = []dns.RR{&dns.AAAA{Hdr: dns.RR_Header{Name: host, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: ttl}, AAAA: net.ParseIP("2607:f8b0:4004:13::3")}}
		v.observe(q, a, at)
	}
	var old videoDNSNames
	for i := 0; i < videoDNSLimit; i++ {
		observe(&old, fmt.Sprintf("rr%d.googlevideo.com.", i), 600, now)
	}
	const latest = "rr-new.googlevideo.com."
	observe(&old, latest, 40, now.Add(time.Second))
	names := old.fresh(now.Add(2 * time.Second))
	if len(names) != videoDNSLimit || names[0] != latest {
		t.Fatal("a recent, valid short TTL question was evicted by idle long TTL records")
	}
	var next videoDNSNames
	for i, h := range names {
		end := next.beginReplay(&old, h)
		if end == nil {
			t.Fatal("no replay")
		}
		observe(&next, h, 1800, now.Add(time.Duration(3+i)*time.Second))
		end()
	}
	observe(&next, "rr-extra.googlevideo.com.", 600, now.Add(20*time.Second))
	after := next.fresh(now.Add(21 * time.Second))
	if len(after) != videoDNSLimit || after[1] != latest {
		t.Fatal("replay arrival order evicted a recently used domain")
	}
	if slices.Contains(next.fresh(now.Add(41*time.Second)), latest) {
		t.Fatal("replay extended original validity")
	}
	observe(&next, "rr-old.googlevideo.com.", 1, now.Add(42*time.Second))
	observe(&next, "rr-last.googlevideo.com.", 60, now.Add(44*time.Second))
	if len(next.fresh(now.Add(45*time.Second))) != videoDNSLimit {
		t.Fatal("expired recent entry displaced a live answer")
	}
}

func TestRouterVideoDNSScope(t *testing.T) {
	for _, engine := range []string{"sing-box", "mihomo"} {
		conf, dirs := coreFixtureConfig(t)
		ports := sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Secret: "fixture", Mode: "tproxy", TProxy: 39006}
		check := func(want bool) {
			t.Helper()
			p, _, err := coreCanonicalConfig(conf, dirs, ports, true, engine)
			if err != nil {
				t.Fatal(err)
			}
			if nativeVideoDNS(p) != want {
				t.Fatalf("%s: expected video handoff %t", engine, want)
			}
		}
		check(false)
		conf.Node[0] = "fixture:vless://00000000-0000-0000-0000-000000000001@example.test:443?type=ws&security=tls"
		check(true)
		conf.Routing.Fallback = "direct"
		check(false)
		conf.Routing.Rules[3].Outbound.Name = "proxy"
		check(true)
	}
}

func TestRouterVideoDNSBoundaries(t *testing.T) {
	var cache videoDNSNames
	now := time.Now()
	for _, name := range []string{"example.com.", "notgooglevideo.com.", "rr.googlevideo.com.invalid.", "a..googlevideo.com.", "a\\.googlevideo.com.", "rr_a.googlevideo.com."} {
		cache.remember(name, now.Add(time.Hour))
	}
	if len(cache.fresh(now)) != 0 {
		t.Fatal("unrelated or malformed host admitted")
	}
	for i := 0; i < 30; i++ {
		cache.remember(fmt.Sprintf("rr%d.googlevideo.com.", i), now.Add(time.Duration(i+1)*time.Minute))
	}
	fresh := cache.fresh(now)
	if len(fresh) != videoDNSLimit || !slices.Contains(fresh, "rr29.googlevideo.com.") {
		t.Fatalf("not bounded by freshness: %v", fresh)
	}
	fresh[0] = "tampered"
	if slices.Contains(cache.fresh(now), "tampered") {
		t.Fatal("live cache exposed")
	}
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	warmVideoDNS(ctx, fresh, func(context.Context, string) bool { calls.Add(1); return true })
	if calls.Load() != 0 {
		t.Fatal("retired core still warming")
	}
	attempts, success := warmVideoDNS(context.Background(), fresh, func(ctx context.Context, host string) bool {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing deadline")
		}
		calls.Add(1)
		return host != fresh[0]
	})
	if int(calls.Load()) != len(fresh) || attempts != len(fresh) || success != len(fresh)-1 {
		t.Fatal("not exactly one call per host")
	}
}
