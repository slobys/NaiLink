// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
	dns "github.com/miekg/dns"
)

// A LAN client can keep an AAAA answer longer than the core serving it.
// Transfer only recent video questions, never IP bindings or another
// engine's DNS policy. No persistent history or periodic refresh.
const videoDNSLimit = 12

type videoDNSNames struct {
	mu      sync.Mutex
	names   map[string]videoDNSStamp
	warming map[string]videoDNSStamp
}

type videoDNSStamp struct {
	seen, expires time.Time
}

func (s videoDNSStamp) compare(other videoDNSStamp) int {
	if c := s.seen.Compare(other.seen); c != 0 {
		return c
	}
	// dae cache snapshots have a deadline but no client access timestamp.
	return s.expires.Compare(other.expires)
}

// Keep a background replay from turning the first answer into the oldest
// entry (or granting any name a new ten-minute lifetime) on the next switch.
func (v *videoDNSNames) beginReplay(from *videoDNSNames, host string) func() {
	from.mu.Lock()
	stamp, ok := from.names[host]
	from.mu.Unlock()
	if !ok || !stamp.expires.After(time.Now()) {
		return nil
	}
	v.mu.Lock()
	if v.warming == nil {
		v.warming = make(map[string]videoDNSStamp)
	}
	v.warming[host] = stamp
	v.mu.Unlock()
	return func() {
		v.mu.Lock()
		delete(v.warming, host)
		v.mu.Unlock()
	}
}

func videoHost(name string) bool {
	if !strings.HasSuffix(name, ".googlevideo.com.") || len(name) > 254 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range label {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return false
			}
		}
	}
	return true
}

func (v *videoDNSNames) remember(name string, expires time.Time) {
	v.record(name, videoDNSStamp{expires: expires}, time.Now())
}

func (v *videoDNSNames) record(name string, stamp videoDNSStamp, now time.Time) {
	name = strings.ToLower(name)
	if !videoHost(name) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.names == nil {
		v.names = make(map[string]videoDNSStamp)
	}
	if prev, ok := v.warming[name]; ok {
		if cur, exists := v.names[name]; exists && cur.seen.After(prev.seen) && cur.expires.After(now) {
			return
		}
		stamp.seen = prev.seen
		if prev.expires.Before(stamp.expires) {
			stamp.expires = prev.expires
		}
	}
	if !stamp.expires.After(now) {
		return
	}
	v.names[name] = stamp
	if len(v.names) > videoDNSLimit {
		oldest := name
		for key, t := range v.names {
			if !t.expires.After(now) {
				oldest = key
				break
			}
			if t.compare(v.names[oldest]) < 0 {
				oldest = key
			}
		}
		delete(v.names, oldest)
	}
}

func (v *videoDNSNames) observe(q, a *dns.Msg, now time.Time) {
	if len(q.Question) != 1 || q.Question[0].Qtype != dns.TypeAAAA || q.Question[0].Qclass != dns.ClassINET || q.Opcode != dns.OpcodeQuery || !mhValidDNSAnswer(q, a) || a.Truncated || a.Rcode != dns.RcodeSuccess {
		return
	}
	name := strings.ToLower(q.Question[0].Name)
	if !videoHost(name) {
		return
	}
	ttl := uint32(600)
	for _, rr := range a.Answer {
		ttl = min(ttl, rr.Header().Ttl)
		if ttl == 0 {
			return
		}
	}
	for _, rr := range a.Answer {
		if ip, ok := rr.(*dns.AAAA); ok && ip.AAAA.To4() == nil && ip.AAAA.IsGlobalUnicast() && !ip.AAAA.IsPrivate() {
			v.record(name, videoDNSStamp{seen: now, expires: now.Add(time.Duration(ttl) * time.Second)}, now)
			return
		}
	}
}

func (v *videoDNSNames) fresh(now time.Time) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var names []string
	for name, stamp := range v.names {
		if stamp.expires.After(now) {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b string) int { return v.names[b].compare(v.names[a]) })
	return names
}

// Only transparent TPROXY sessions with an active WS preference participate.
func nativeVideoDNS(profile sbObject) bool {
	groups := nativeYouTubeTCPGroups(mhObjects(profile["outbounds"]))
	if len(groups) == 0 {
		return false
	}
	route, _ := profile["route"].(sbObject)
	if groups[mhString(route["final"])] {
		return true
	}
	for _, r := range mhObjects(route["rules"]) {
		if groups[mhString(r["outbound"])] {
			return true
		}
	}
	return false
}

func snapshotVideoDNS(session routerCoreSession) *videoDNSNames {
	now := time.Now()
	switch s := session.(type) {
	case *routerSingBoxSession:
		s = s.current()
		if !s.videoTCP {
			return nil
		}
		if s.dnsIngress != nil {
			return &s.dnsIngress.video
		}
		if s.dnsBridge != nil {
			return &s.dnsBridge.video
		}
	case *routerDaeSession:
		routerLifecycleMu.RLock()
		defer routerLifecycleMu.RUnlock()
		if plane := routerServingPlane; plane != nil {
			var names videoDNSNames
			plane.RouterVisitVideoAAAA(now, names.remember)
			return &names
		}
	}
	return nil
}

func (m *routerCoreManager) resumeVideoDNS(session routerCoreSession, recent *videoDNSNames) {
	if recent == nil {
		return
	}
	names := recent.fresh(time.Now())
	if len(names) == 0 {
		return
	}
	run := func(ctx context.Context, lookup func(context.Context, string) bool) {
		attempted, ready := warmVideoDNS(ctx, names, lookup)
		m.log.WithField("questions", len(names)).WithField("attempted", attempted).WithField("answers", ready).Info("Video DNS handoff finished")
	}
	switch s := session.(type) {
	case *routerSingBoxSession:
		s = s.current()
		if !s.videoTCP {
			return
		}
		var ctx context.Context
		var next *videoDNSNames
		if s.dnsIngress != nil {
			ctx = s.dnsIngress.ctx
			next = &s.dnsIngress.video
		} else if s.dnsBridge != nil {
			ctx = s.dnsBridge.ctx
			next = &s.dnsBridge.video
		} else {
			return
		}
		addr := routercore.SocksAddress(s.ports.DNS)
		go run(ctx, func(ctx context.Context, h string) bool {
			done := next.beginReplay(recent, h)
			if done == nil {
				return false
			}
			defer done()
			q := new(dns.Msg).SetQuestion(h, dns.TypeAAAA)
			answer, err := routerNativeDNSExchange(ctx, "udp", addr, q)
			if err != nil || !mhValidDNSAnswer(q, answer) || answer.Truncated || answer.Rcode != dns.RcodeSuccess {
				return false
			}
			for _, rr := range answer.Answer {
				if _, ok := rr.(*dns.AAAA); ok {
					return true
				}
			}
			return false
		})
	case *routerDaeSession:
		routerLifecycleMu.RLock()
		plane := routerServingPlane
		routerLifecycleMu.RUnlock()
		if plane != nil {
			go run(context.Background(), plane.RouterWarmVideoAAAA)
		}
	}
}

// Best effort only, after the switch is committed. Keep CPU and concurrent
// upstream requests bounded, and never delay a failed switch or rollback.
func warmVideoDNS(parent context.Context, names []string, lookup func(context.Context, string) bool) (int, int) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// A slow lookup must not strand the remaining questions in the same worker.
	work := make(chan string, len(names))
	for _, h := range names {
		work <- h
	}
	close(work)
	var totals [2]struct{ attempts, answers int }
	var wg sync.WaitGroup
	for i := 0; i < min(len(totals), len(names)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for host := range work {
				if ctx.Err() != nil {
					return
				}
				attempt, stop := context.WithTimeout(ctx, 2*time.Second)
				totals[i].attempts++
				if lookup(attempt, host) {
					totals[i].answers++
				}
				stop()
			}
		}()
	}
	wg.Wait()
	return totals[0].attempts + totals[1].attempts, totals[0].answers + totals[1].answers
}
