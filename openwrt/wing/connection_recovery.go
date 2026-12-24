// SPDX-License-Identifier: AGPL-3.0-only
package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/daeuniverse/dae/common/consts"
	"github.com/daeuniverse/dae/component/dns"
	"github.com/daeuniverse/dae/component/outbound/dialer"
	"github.com/daeuniverse/outbound/netproxy"
	dnsmessage "github.com/miekg/dns"
	"github.com/sirupsen/logrus"
)

type routerRouteObserverKey struct{}

// WithRouterRouteObserver observes the outlet which actually connected,
// including a successful retry within the selected group.
func WithRouterRouteObserver(ctx context.Context, observe func(group, node string)) context.Context {
	return context.WithValue(ctx, routerRouteObserverKey{}, observe)
}

func routerCheckDNSStream(up *dns.Upstream, candidate *dnsDialerCandidate) bool {
	if up == nil || up.Scheme != dns.UpstreamScheme_TCP_UDP || candidate == nil || candidate.dialArg == nil {
		return false
	}
	a := candidate.dialArg
	return a.l4proto == consts.L4ProtoStr_UDP && a.bestDialer.RouterHasSecureWS() &&
		a.bestOutbound != nil && len(a.bestOutbound.Dialers) == 1 && !a.mptcp
}

// With UDP-over-WebSocket every concurrent cold lookup needs its own
// encrypted tunnel. TCP DNS can pipeline the same burst on one tunnel.
// Consider only unpenalized candidates from the normal route selection.
func routerPickDNSCandidate(up *dns.Upstream, best, next *dnsDialerCandidate) *dnsDialerCandidate {
	chosen := pickBetterDnsDialerCandidate(best, next)
	if !routerCheckDNSStream(up, best) || next == nil || next.dialArg == nil {
		return chosen
	}
	a, b := best.dialArg, next.dialArg
	if b.l4proto != consts.L4ProtoStr_TCP || a.bestDialer != b.bestDialer || a.bestOutbound != b.bestOutbound ||
		a.ipversion != b.ipversion || a.bestTarget != b.bestTarget || a.mark != b.mark || a.mptcp != b.mptcp ||
		(next.latency > best.latency && next.latency-best.latency > 200*time.Millisecond) {
		return chosen
	}
	// Keep the original path score when comparing different IP families.
	arg := *b
	arg.routerUDPBackup = true
	return &dnsDialerCandidate{dialArg: &arg, latency: chosen.latency}
}

// Reserve time for one other transport on hybrid upstreams only.
func routerDNSPrimaryTimeout(ctx context.Context, upstream *dns.Upstream, arg *dialArgument) time.Duration {
	if upstream == nil || upstream.Scheme != dns.UpstreamScheme_TCP_UDP || arg == nil {
		return consts.DefaultDialTimeout
	}
	budget := 1500 * time.Millisecond
	if arg.l4proto != consts.L4ProtoStr_UDP {
		if !arg.routerUDPBackup || arg.l4proto != consts.L4ProtoStr_TCP {
			return consts.DefaultDialTimeout
		}
		budget = 2500 * time.Millisecond
	}
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline) / 2; remaining < budget {
			budget = remaining
		}
	}
	return budget
}

// Only a single ordinary read on the preselected, same-node WS path may
// overlap its existing fallback. Never send UPDATEs, zone transfers, or
// signed queries twice. Do not shorten the primary's own success window.
var routerDNSOverlapSlot = make(chan struct{}, 1)

func routerDNSCanOverlap(ctx context.Context, up *dns.Upstream, arg *dialArgument, data []byte) bool {
	if up == nil || up.Scheme != dns.UpstreamScheme_TCP_UDP || arg == nil || !arg.routerUDPBackup ||
		arg.l4proto != consts.L4ProtoStr_TCP || ctx.Err() != nil || len(data) < 17 || len(data) > 1232 || len(routerDNSOverlapSlot) > 0 {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 3*time.Second {
		return false
	}
	var query dnsmessage.Msg
	if query.Unpack(data) != nil || query.Response || query.Opcode != dnsmessage.OpcodeQuery ||
		len(query.Question) != 1 || query.Question[0].Qclass != dnsmessage.ClassINET ||
		len(query.Answer)+len(query.Ns) != 0 || len(query.Extra) > 1 ||
		(len(query.Extra) == 1 && query.IsEdns0() == nil) {
		return false
	}
	switch query.Question[0].Qtype {
	case dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeHTTPS:
		return true
	default:
		return false
	}
}

func (c *DnsController) routerDNSOverlap(ctx context.Context, up *dns.Upstream, arg *dialArgument, data []byte, delay time.Duration, slot chan struct{}) (*dnsmessage.Msg, *dialArgument, error) {
	primaryCtx, stopTCP := context.WithTimeout(ctx, routerDNSPrimaryTimeout(ctx, up, arg))
	defer stopTCP()
	secondary, stopUDP := context.WithCancel(ctx)
	defer stopUDP()
	backup := *arg
	backup.l4proto, backup.routerUDPBackup = consts.L4ProtoStr_UDP, false
	var reply *dnsmessage.Msg
	var backupErr error
	send := func() {
		udp, cancel := context.WithTimeout(secondary, consts.DefaultDialTimeout)
		defer cancel()
		reply, backupErr = c.forwardWithDialArg(udp, up, &backup, data)
	}
	done := make(chan struct{})
	timer := time.AfterFunc(delay, func() {
		defer close(done)
		if secondary.Err() != nil {
			return
		}
		send()
		// A truncation, refusal or transient upstream error must not
		// supersede a TCP answer that is still in flight.
		if backupErr == nil && reply != nil && !reply.Truncated && (reply.Rcode == dnsmessage.RcodeSuccess || reply.Rcode == dnsmessage.RcodeNameError) {
			stopTCP()
		}
	})
	msg, err := c.forwardWithDialArg(primaryCtx, up, arg, data)
	if timer.Stop() {
		<-slot
		if err != nil && ctx.Err() == nil {
			send()
		}
	} else {
		if err == nil {
			stopUDP()
		}
		// Join the callback before returning any request-scoped data.
		<-done
		time.AfterFunc(5*time.Second, func() { <-slot })
	}
	if ctx.Err() != nil {
		return nil, arg, ctx.Err()
	}
	if err == nil {
		return msg, arg, nil
	}
	if backupErr != nil {
		return nil, &backup, fmt.Errorf("tcp forward failed: %w; udp fallback failed: %v", err, backupErr)
	}
	return reply, &backup, nil
}

func routerHasTCPBackup(res *proxyDialResult, p *proxyDialParam) bool {
	if p.Network != "tcp" || p.Excluded != nil || res.Outbound == nil || res.Outbound.GetSelectionPolicy() == consts.DialerSelectionPolicy_Fixed || len(res.Outbound.Dialers) < 2 || !isProxyBackedDialer(res.Dialer) {
		return false
	}
	other, _, _, err := res.Outbound.SelectWithExclusionResult(res.SelectionNetworkTypeObj, res.IsDialIp, res.Dialer)
	return err == nil && other != nil && other != res.Dialer && isProxyBackedDialer(other)
}

func routerTCPPrimaryBudget(remaining, interval time.Duration, sample dialer.DialerProbeObservationSnapshot) time.Duration {
	budget := remaining / 2
	age := time.Since(sample.CheckedAt)
	if !sample.Alive || !sample.HasLatency || sample.Latency <= 0 || interval <= 0 || age < 0 || age/2 > interval || sample.Latency >= budget/4 {
		return budget
	}
	// A recent, fast health check gives a ceiling for a stalled connect.
	// Keep headroom for jitter and preserve the full split for slow links.
	return min(budget, max(1500*time.Millisecond, 4*sample.Latency))
}

// Retry only connection establishment failures, before the application relay
// starts. Authentication/configuration errors are not hidden by generic retry.
func routerRetryableConnectError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ETIMEDOUT) || errors.Is(err, syscall.EPIPE)
}

func (c *ControlPlane) routerRouteDial(ctx context.Context, p *proxyDialParam) (netproxy.Conn, *proxyDialResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	caller := ctx
	// A backup shares one overall dial deadline, rather than extending it to 16s.
	ctx, stop := context.WithTimeout(ctx, consts.DefaultDialTimeout)
	defer stop()
	params := *p
	var lastRes *proxyDialResult
	var lastErr error
	retryingProxy := false
	for attempt := range 2 {
		if err := ctx.Err(); err != nil {
			return nil, lastRes, err
		}
		selectStarted := time.Now()
		res, err := c.chooseProxyDialer(ctx, &params)
		if c.log != nil && c.log.IsLevelEnabled(logrus.DebugLevel) {
			c.routerLogAttempt("route_select", attempt+1, selectStarted, err, logrus.Fields{"network": params.Network})
		}
		if err != nil {
			if retryingProxy {
				return nil, lastRes, lastErr
			}
			return nil, res, err
		}
		// A concurrent policy change must not make a retry cross groups or retry
		// the failed node. Fixed selections always keep the user's chosen node.
		if retryingProxy && (res.Outbound != lastRes.Outbound || res.Dialer == lastRes.Dialer || res.Outbound.GetSelectionPolicy() == consts.DialerSelectionPolicy_Fixed || !isProxyBackedDialer(res.Dialer)) {
			return nil, lastRes, lastErr
		}
		hasBackup := attempt == 0 && routerHasTCPBackup(res, &params)
		budget := consts.DefaultDialTimeout
		if hasBackup {
			deadline, _ := ctx.Deadline()
			sample := res.Dialer.SnapshotLastProbe(res.SelectionNetworkTypeObj)
			budget = routerTCPPrimaryBudget(time.Until(deadline), res.Dialer.CheckInterval, sample)
		}
		dialCtx, cancel := context.WithTimeout(ctx, budget)
		dialStarted := time.Now()
		var conn netproxy.Conn
		if params.Network == "tcp" && params.Dest.Port() == 443 && params.Src.Addr().IsPrivate() {
			conn, err = res.Dialer.DialRouterHTTPS(dialCtx, res.Network, res.DialTarget)
		} else {
			conn, err = res.Dialer.DialContext(dialCtx, res.Network, res.DialTarget)
		}
		attemptErr := dialCtx.Err()
		cancel()
		if err == nil && attemptErr != nil {
			err = attemptErr
		}
		if c.log != nil && c.log.IsLevelEnabled(logrus.DebugLevel) {
			fields := logrus.Fields{"network": params.Network}
			if res.Outbound != nil {
				fields["outbound"] = res.Outbound.Name
			}
			if res.Dialer.Property() != nil {
				fields["dialer"] = res.Dialer.Property().Name
			}
			c.routerLogAttempt("proxy_connect", attempt+1, dialStarted, err, fields)
		}
		// Dialers can race cancellation and still return a socket. Never leak it,
		// or return a connection which belongs to an already cancelled operation.
		if parentErr := ctx.Err(); parentErr != nil {
			if conn != nil {
				_ = conn.SetDeadline(time.Now())
				_ = conn.Close()
			}
			if caller.Err() == nil {
				notifyProxyDialerHealthCheck(res.Dialer, consts.L4ProtoStr(params.Network), parentErr)
			}
			return nil, res, parentErr
		}
		if err == nil {
			if observe, ok := caller.Value(routerRouteObserverKey{}).(func(string, string)); ok && res.Outbound != nil {
				node := ""
				if res.Dialer != nil && res.Dialer.Property() != nil {
					node = res.Dialer.Property().Name
				}
				observe(routerDiagnosticLabel(res.Outbound.Name), routerDiagnosticLabel(node))
			}
			return conn, res, nil
		}
		if conn != nil {
			_ = conn.SetDeadline(time.Now())
			_ = conn.Close()
		}
		lastRes, lastErr = res, err
		l4proto := consts.L4ProtoStr(params.Network)
		if res.SelectionNetworkTypeObj != nil {
			l4proto = res.SelectionNetworkTypeObj.L4Proto
		}
		notifyProxyDialerHealthCheck(res.Dialer, l4proto, err)
		if attempt == 0 && shouldForceMarkUnavailableOnProxyDialError(err) {
			// Preserve existing recovery from an unavailable local address family.
			if res.SelectionNetworkTypeObj != nil {
				res.Dialer.ReportUnavailableForced(res.SelectionNetworkTypeObj, fmt.Errorf("proxy dial failed: %w", err))
			}
			continue
		}
		if !hasBackup || !routerRetryableConnectError(err) {
			return nil, res, err
		}
		params.Excluded = res.Dialer
		retryingProxy = true
		if c.log != nil {
			c.log.WithFields(logrus.Fields{"outbound": res.Outbound.Name, "network": params.Network}).Debug("TCP connect failed; trying another node in the same group")
		}
	}
	return nil, lastRes, lastErr
}
