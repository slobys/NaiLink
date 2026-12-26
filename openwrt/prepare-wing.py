#!/usr/bin/env python3
"""Apply the reviewed router backend additions to the pinned wing working copy.

The Git submodule revision is unchanged. Sources live here in the parent repo
and are included in the release source archive. Unknown local edits are refused.
"""
import argparse
import hashlib
import json
import os
import re
from pathlib import Path
import shutil
import tempfile

HERE = Path(__file__).resolve().parent
ORIGINAL = "ae8c0126a163fce0d7c1abea226579c69c9784f65e1e7f95bd1a8e903d450779"


def router_bundle(text):
    return text.replace('gzip -9 -k', 'gzip -n -9 -k', 1).replace(
        r' \< $$(stat -c %s "{}".gz)', ' -lt $$(stat -c %s "{}".gz)', 1
    )


def router_kernel_dns_health(text):
    # TCP DNS is routed through the control plane just like UDP DNS. Its
    # synthetic outbound has no node health probe; gating it drops the SYN
    # before the userspace DNS-over-TCP handler can accept the connection.
    old = 'if (l4proto == IPPROTO_UDP && dport == bpf_htons(53))\n\t\treturn true;'
    new = 'if ((l4proto == IPPROTO_UDP || l4proto == IPPROTO_TCP) &&\n\t    dport == bpf_htons(53))\n\t\treturn true;'
    if new in text:
        return text
    if text.count(old) != 1:
        raise ValueError("Unknown kernel DNS health gate; review before applying")
    return text.replace(old, new, 1)
TRANSACTION_DEFER = '''defer func() {
		if err == nil {
			tx.Commit()
		} else {
			tx.Rollback()
		}
	}()'''


def router_dns_expiry_test(text):
    name = "func TestDnsController_RemoveDnsRespCache_RecomputesKnowledgeFromRemainingScopedEntries("
    start = text.index(name)
    end = text.index("\nfunc ", start + len(name))
    body = text[start:end]
    if "remainingExpiresAt" not in body:
        expected = '''\trequire.Eventually(t, func() bool {
\t\treturn !ctrl.HasDnsKnowledge(baseKey)
\t}, 300*time.Millisecond, 10*time.Millisecond, "knowledge should expire with the last remaining scoped cache entry, not the removed one")'''
        if "now.Add(25 * time.Millisecond)" not in body or expected not in body:
            raise ValueError("Unknown DNS scoped knowledge test; review before applying")
        body = body.replace('\trequire.NoError(t, ctrl.__updateDnsCacheDeadline', '\tfirstDeadline := time.Now().Add(time.Hour)\n\trequire.NoError(t, ctrl.__updateDnsCacheDeadline', 1)
        body = body.replace('now.Add(25 * time.Millisecond)', 'firstDeadline').replace('now.Add(150 * time.Millisecond)', 'firstDeadline.Add(time.Hour)')
        body = body.replace(expected, '''\tremainingExpiresAt, ok := ctrl.dnsKnowledge.Load(baseKey)
\trequire.True(t, ok)
\trequire.Equal(t, firstDeadline.UnixNano(), remainingExpiresAt, "knowledge must use the remaining scoped entry deadline")
\tctrl.evictExpiredDnsCache(firstDeadline.Add(time.Nanosecond))
\trequire.False(t, ctrl.HasDnsKnowledge(baseKey), "knowledge must expire with the last remaining scoped entry")''')
        text = text[:start] + body + text[end:]
    # Expiry accepts an explicit instant. Do not require a QEMU runner to reach
    # the pre-expiry assertion in 20 ms, or weaken the cache/knowledge checks.
    name = "func TestDnsController_EvictExpiredDnsCache_RemovesKnowledgeForLastScopedEntry("
    start = text.index(name)
    end = text.index("\nfunc ", start + len(name))
    body = text[start:end]
    if "deadline.Add(time.Nanosecond)" in body:
        return text
    if "deadline := now.Add(20 * time.Millisecond)" not in body:
        raise ValueError("Unknown DNS expiry test; review before applying")
    body = body.replace("\trequire.NoError(t, ctrl.__updateDnsCacheDeadline", "\tdeadline := time.Now().Add(time.Hour)\n\trequire.NoError(t, ctrl.__updateDnsCacheDeadline", 1)
    body = body.replace("\t\tdeadline := now.Add(20 * time.Millisecond)\n", "")
    body = body.replace("\ttime.Sleep(40 * time.Millisecond)\n\tctrl.evictExpiredDnsCache(time.Now())", "\tctrl.evictExpiredDnsCache(deadline.Add(time.Nanosecond))")
    return text[:start] + body + text[end:]


def router_health_http(text):
    if "routerFinishHealthResponse(resp, cancel)" not in text:
        request = '\treq, err := http.NewRequestWithContext(ctx, method, u.String(), nil)'
        close = '\tdefer func() { _ = resp.Body.Close() }()'
        if text.count(request) != 1 or text.count(close) != 1:
            raise ValueError("Unknown HTTP health check; review before applying")
        text = text.replace(request, '\tctx, cancel := context.WithCancel(ctx)\n\tdefer cancel()\n' + request, 1)
        text = text.replace(close, '\tdefer routerFinishHealthResponse(resp, cancel)', 1)
    if "common.NaiLinkWorkerLink(" in text:
        return text
    changes = (
        ('\tcycle := d.CheckInterval\n', '''\tcycle := d.CheckInterval
\tworker := d.property != nil && common.NaiLinkWorkerLink(d.property.Link, d.property.Address)
\tif worker {
\t\tcycle = max(cycle, common.NaiLinkWorkerProbeInterval)
\t}
\tvar nextWorkerCheck time.Time
'''),
        ('initialConnectivityCheckJitterWindow(cycle, getActiveDialerCount())', 'initialConnectivityCheckJitterWindow(d.CheckInterval, getActiveDialerCount())'),
        ('\t\tinitialDelay += cycle\n', '''\t\tinitialDelay += cycle
\t\tif worker {
\t\t\tnextWorkerCheck = time.Now().Add(cycle)
\t\t}
'''),
        ('\t\td.TcpCheckOptionRaw.Reset()\n', '''\t\t// Network-ready and emergency notifications share the same budget.
\t\t// A skipped notification does not change the timer or node health.
\t\tif worker {
\t\t\tnow := time.Now()
\t\t\tif now.Before(nextWorkerCheck) {
\t\t\t\tcontinue
\t\t\t}
\t\t\tnextWorkerCheck = now.Add(cycle)
\t\t\t// Update all transports in this round without triggering another
\t\t\t// round when the other protocol is notified immediately after it.
\t\t\tcheckFamily = ""
\t\t}
\n\t\td.TcpCheckOptionRaw.Reset()
'''),
        ('\t\tif isFirstCheck {\n\t\t\tnextDelay = time.Duration(fastrand.Int63n(int64(cycle)))',
         '''\t\tif isFirstCheck {
\t\t\tif !worker {
\t\t\t\tnextDelay = time.Duration(fastrand.Int63n(int64(cycle)))
\t\t\t}'''),
    )
    for before, after in changes:
        if text.count(before) != 1:
            raise ValueError("Unknown automatic health scheduler; review before applying")
        text = text.replace(before, after, 1)
    if '"github.com/daeuniverse/dae/common"' not in text:
        text = text.replace('import (\n', 'import (\n\t"github.com/daeuniverse/dae/common"\n', 1)
    return text


def router_health_dialer(text):
    if 'routerReady *routerReadyTLS' not in text:
        for anchor, replacement in (
            ('type Dialer struct {', 'type Dialer struct {\n\trouterReady *routerReadyTLS'),
            ('d.Dialer = dialer', 'd.Dialer = dialer\n\td.routerReady = newRouterReadyTLS(d)'),
            ('func (d *Dialer) Close() error {\n\td.cancel()', 'func (d *Dialer) Close() error {\n\td.cancel()\n\td.routerReady.close()'),
        ):
            if text.count(anchor) != 1:
                raise ValueError("Unknown dialer lifetime; review WebSocket preparation")
            text = text.replace(anchor, replacement)
    text = text.replace('return &netproxy.FakeNetConn{\n\t\t\t\t\tConn:  conn,\n\t\t\t\t\tLAddr: nil,\n\t\t\t\t\tRAddr: nil,\n\t\t\t\t}, nil', 'return routerCheckConn(conn), nil', 1)
    if 'IdleConnTimeout:       idleTimeout,' in text:
        return text
    client = '\tcli := &http.Client{\n'
    timeout = 'IdleConnTimeout:       90 * time.Second,'
    if text.count(client) != 1 or text.count(timeout) != 1:
        raise ValueError("Unknown HTTP health transport; review before applying")
    text = text.replace(client, '''\t// Keep an already reusable Worker tunnel across the longer check interval.
\tidleTimeout := 90 * time.Second
\tif d.CheckInterval <= common.NaiLinkWorkerProbeInterval && d.property != nil &&
\t\tcommon.NaiLinkWorkerLink(d.property.Link, d.property.Address) {
\t\tidleTimeout = common.NaiLinkWorkerProbeInterval + time.Minute
\t}
''' + client, 1)
    return text.replace(timeout, 'IdleConnTimeout:       idleTimeout,', 1)


def router_node_model(text):
    text = text.replace('if strings.HasPrefix(strings.TrimSpace(link), "singbox://") || strings.HasPrefix(strings.TrimSpace(link), "{")', 'if routercore.IsNativeURI(link) || strings.HasPrefix(strings.TrimSpace(link), "{")')
    if 'routerNativeNode(link, tag, subscriptionId)' not in text:
        text = text.replace('if !strings.Contains(link, "://") {', 'if routercore.IsNativeURI(link) || strings.HasPrefix(strings.TrimSpace(link), "{") { return routerNativeNode(link, tag, subscriptionId) }\n\tif !strings.Contains(link, "://") {', 1)
    if 'routerChainNode(link, tag, subscriptionId)' not in text:
        text = text.replace('if routercore.IsNativeURI(link)', 'if strings.Count(link, routercore.ChainSeparator) == 1 { return routerChainNode(link, tag, subscriptionId) }\n\tif routercore.IsNativeURI(link)', 1)
    if 'routerMihomoNode(link, tag, subscriptionId)' not in text:
        text = text.replace('if routercore.IsNativeURI(link)', 'if routercore.RequiresMihomo(link) { return routerMihomoNode(link, tag, subscriptionId) }\n\tif routercore.IsNativeURI(link)', 1)
    if '"github.com/daeuniverse/dae-wing/routercore"' not in text:
        text = text.replace('import (', 'import (\n\t"github.com/daeuniverse/dae-wing/routercore"', 1)
    text = text.replace("dialer.InstanceOption{DisableCheck: false}", "dialer.InstanceOption{DisableCheck: true}")
    if "defer d.Close()" not in text:
        text = text.replace("property := d.Property()", "defer d.Close()\n\tproperty := d.Property()", 1)
    text = text.replace('if err != nil {\n\t\treturn nil, err\n\t}\n\tdefer d.Close()', 'if err != nil {\n\t\treturn nil, routercore.OptionProblem("invalid_node")\n\t}\n\tdefer d.Close()', 1)
    return text


def router_transactions(text):
    if "func importNode(" in text:
        text = text.replace('Where("link = ?", arg.Link)', 'Where("link = ?", m.Link)')
    text = re.sub(r'(func Update\([^\n]+\)) \(\*Resolver, error\)', r'\1 (result *Resolver, err error)', text)
    text = text.replace(') (int32, error) {', ') (n int32, err error) {')
    return text.replace(TRANSACTION_DEFER, 'defer db.FinishTransaction(tx, &err)')


def router_auth(text):
    text = text.replace('[]string{cfgDir}', '[]string{cfgDir, cfgDir + "/geodata/current"}')
    text = (text.replace('ctx := context.Background()', 'ctx := r.Context()')
            .replace('db.DB(context.TODO()).Model(&db.User{})', 'db.DB(r.Context()).Model(&db.User{})')
            .replace('err == nil && time.Now().Before(expireAt.Time)', 'err == nil && expireAt != nil && time.Now().Before(expireAt.Time)'))
    text = text.replace('\t\ttx2.Commit()', '\t\tif err2 := tx2.Commit().Error; err2 != nil { return fmt.Errorf("%w; %v", err, err2) }')
    if 'mux.HandleFunc("/health/ready"' not in text:
        text = text.replace('mux := http.NewServeMux()', 'mux := http.NewServeMux()\n\t\t\tmux.HandleFunc("/health/ready", routerReadinessHandler)', 1)
    return text.replace('\ttx.Commit()\n\treturn nil', '\treturn tx.Commit().Error')


def router_lifecycle(text):
    if 'Core *routerCoreSwitch' not in text:
        text = text.replace('Callback chan<- error', 'Callback chan<- error\n\tCore *routerCoreSwitch', 1)
    if '*RouterGeodataTransaction' not in text:
        text = text.replace('Callback chan<- error', 'Callback chan<- error\n\tGeodata *RouterGeodataTransaction', 1)
    if 'routerSetGeodataRoot(externGeoDataDirs)' not in text:
        text = text.replace('defer close(GracefullyExit)', 'defer close(GracefullyExit)\n\trouterSetGeodataRoot(externGeoDataDirs)', 1)
    if 'routerRecoverGeodata()' not in text:
        text = text.replace('routerSetGeodataRoot(externGeoDataDirs)', 'routerSetGeodataRoot(externGeoDataDirs)\n\tif err := routerRecoverGeodata(); err != nil { return err }', 1)
    if 'routerBeginGeodata(newConf.Geodata)' not in text:
        text = text.replace('newConf.Callback <- nil', 'if newConf.Geodata != nil { _, err := routerBeginGeodata(newConf.Geodata); newConf.Callback <- err } else { newConf.Callback <- nil }', 1)
    if 'routerCommitGeodata(newConf.Geodata)' not in text:
        text = text.replace('_, err := routerBeginGeodata(newConf.Geodata); newConf.Callback <- err', '_, err := routerBeginGeodata(newConf.Geodata); if err == nil { err = routerCommitGeodata(newConf.Geodata) }; newConf.Callback <- err', 1)
    if 'var pendingGeodata *RouterGeodataTransaction' not in text:
        text = text.replace('var chCallback chan<- error', 'var chCallback chan<- error\n\tvar pendingGeodata *RouterGeodataTransaction', 1)
        text = text.replace('chCallback = newReloadMsg.Callback', 'chCallback = newReloadMsg.Callback\n\t\t\tpendingGeodata = newReloadMsg.Geodata', 1)
        text = text.replace('chCallback <- errReload', 'if errReload == nil && pendingGeodata != nil { errReload = routerCommitGeodata(pendingGeodata) }; pendingGeodata = nil\n\t\t\t\tchCallback <- errReload', 1)
    if 'routerBeginGeodata(newReloadMsg.Geodata)' not in text:
        text = text.replace('newConf := newReloadMsg.Config', '''newConf := newReloadMsg.Config
            var rollbackGeodata func() error
            if newReloadMsg.Geodata != nil {
                var geoErr error
                rollbackGeodata, geoErr = routerBeginGeodata(newReloadMsg.Geodata)
                if geoErr != nil { newReloadMsg.Callback <- geoErr; continue }
                newConf = conf
            }''', 1)
        text = text.replace('// Load last config back.', '''// Restore the old asset pointer before the fallback reads the old config.
                if rollbackGeodata != nil { if geoErr := rollbackGeodata(); geoErr != nil { log.Error("[Reload] Cannot restore previous geodata") } }
                // Load last config back.''', 1)
    text = text.replace('"sync"', '"sync"\n\t"sync/atomic"') if '"sync/atomic"' not in text else text
    text = text.replace('var c *control.ControlPlane', 'var currentControlPlane atomic.Pointer[control.ControlPlane]')
    text = text.replace('func ControlPlane() (*control.ControlPlane, error) {\n\tif c == nil', 'func ControlPlane() (*control.ControlPlane, error) {\n\tc := currentControlPlane.Load()\n\tif c == nil')
    text = text.replace('c, err = newControlPlane(log, nil, nil, conf, externGeoDataDirs)', 'c, err := newControlPlane(log, nil, nil, conf, externGeoDataDirs)')
    if 'defer currentControlPlane.Store(nil)' not in text:
        text = text.replace('\t// Serve tproxy TCP/UDP server util signals.', '\tcurrentControlPlane.Store(c)\n\tdefer currentControlPlane.Store(nil)\n\n\t// Serve tproxy TCP/UDP server util signals.')
    # The serve goroutines must retain their own plane/logger, rather than read
    # variables which the reload loop replaces while an old instance exits.
    text = text.replace('go func() {\n\t\treadyChan :=', 'go func(c *control.ControlPlane, log *logrus.Logger, port uint16) {\n\t\tvar err error\n\t\treadyChan :=', 1)
    text = text.replace('readyChan, conf.Global.TproxyPort)', 'readyChan, port)', 1)
    text = text.replace('\t}()\n\treloading := false', '\t}(c, log, conf.Global.TproxyPort)\n\treloading := false', 1)
    text = text.replace('go func() {\n\t\t\t\t\tif err := c.Serve', 'go func(c *control.ControlPlane, log *logrus.Logger) {\n\t\t\t\t\tif err := c.Serve', 1)
    text = text.replace('\t\t\t\t}()\n\t\t\t\t<-readyChan', '\t\t\t\t}(c, log)\n\t\t\t\t<-readyChan', 1)
    if '\t\t\trouterPublishControlPlane(c, conf)' not in text:
        text = text.replace('\t\t\tc = newC\n\t\t\tconf =', '\t\t\tc = newC\n\t\t\tcurrentControlPlane.Store(c)\n\t\t\tconf =')
    text = text.replace('currentControlPlane.Store(c)', 'routerPublishControlPlane(c, conf)')
    text = text.replace('routerPublishControlPlane(c, conf)\n\t\t\tconf = newConf', 'conf = newConf\n\t\t\trouterPublishControlPlane(c, conf)')
    text = text.replace('oldC.Close()', 'routerCloseControlPlane(oldC)').replace('c.Close()', 'routerCloseControlPlane(c)')
    if 'routerSaveRestartDNS(log, c, conf)' not in text:
        text = text.replace('\tif e := routerCloseControlPlane(c);', '\trouterSaveRestartDNS(log, c, conf)\n\tif e := routerCloseControlPlane(c);')
    if 'routerRestoreRestartDNS(log, conf, dnsCache)' not in text:
        text = text.replace('\n\t// Print configuration.', '\n\tdnsCache = routerRestoreRestartDNS(log, conf, dnsCache)\n\t// Print configuration.', 1)
    if 'routerMarkServing(c)' not in text:
        text = text.replace('<-readyChan', '<-readyChan\n\t\t\trouterMarkServing(c)')
    text = text.replace('\n\t\t\tWaitForNetwork(log)', '\n\t\t\trouterWaitForNetwork(log)')
    if 'func routerRunDAE(' not in text:
        begin = text.index('func Run(')
        body = text[begin:].replace('func Run(', 'func routerRunDAE(', 1).replace('dry bool)', 'dry bool, reload chan *ReloadMessage)', 1)
        body = body.replace('defer close(GracefullyExit)', '').replace('ChReloadConfigs', 'reload')
        text = text[:begin] + body
    if 'routerSessionFinished := make(chan struct{})' not in text:
        begin = text.index('func routerRunDAE(')
        head = text.index('\n', begin)
        text = text[:head] + '\n\trouterSessionFinished := make(chan struct{})\n\tdefer close(routerSessionFinished)' + text[head:]
        body = text[begin:].replace('reload <- nil', 'select { case reload <- nil: case <-routerSessionFinished: }')
        text = text[:begin] + body
    if 'var routerServeWG sync.WaitGroup' not in text:
        text = text.replace('defer close(routerSessionFinished)', 'var routerFinishOnce sync.Once\n\trouterFinishSession := func() { routerFinishOnce.Do(func(){close(routerSessionFinished)}) }\n\tdefer routerFinishSession()', 1)
        text = text.replace('var listener *control.Listener', 'var listener *control.Listener\n\tvar routerServeWG sync.WaitGroup', 1)
        text = text.replace('go func(c *control.ControlPlane, log *logrus.Logger, port uint16) {', 'routerServeWG.Add(1)\n\tgo func(c *control.ControlPlane, log *logrus.Logger, port uint16) {\n\t\tdefer routerServeWG.Done()', 1)
        text = text.replace('go func(c *control.ControlPlane, log *logrus.Logger) {', 'routerServeWG.Add(1)\n\t\t\t\tgo func(c *control.ControlPlane, log *logrus.Logger) {\n\t\t\t\t\tdefer routerServeWG.Done()', 1)
        text = text.replace('if e := routerCloseControlPlane(c); e != nil {', 'e := routerCloseControlPlane(c)\n\trouterFinishSession()\n\trouterServeWG.Wait()\n\tif listener != nil { _ = listener.Close() }\n\tif e != nil {', 1)
    text = text.replace('\t\t\t\t<-readyChan\n\t\t\trouterMarkServing(c)', '\t\t\t\tif !<-readyChan { break loop }\n\t\t\trouterMarkServing(c)')
    text = text.replace('\t\t\t<-readyChan\n\t\t\trouterMarkServing(c)', '\t\t\tif !<-readyChan { return }\n\t\t\trouterMarkServing(c)')
    if 'routerDaeServe(' not in text:
        start = text.index('\t\tvar err error\n\t\treadyChan :=')
        end = text.index('\t\t// Exit', start)
        text = text[:start] + '''\t\trouterServeErrors <- routerDaeServe(control.GetDaeNetns().With, func(readyChan chan<- bool) error {
            var serveErr error
            listener, serveErr = c.ListenAndServe(readyChan, port)
            return serveErr
        }, func() {
            routerMarkServing(c)
            log.Infoln("Ready")
        })
''' + text[end:]
        text = text.replace('var routerServeWG sync.WaitGroup', 'var routerServeWG sync.WaitGroup\n\tvar routerServeErrors = make(chan error, 1)', 1)
        text = text.replace('\t\tcase nil:\n\t\t\t/* dae-wing start */', '''\t\tcase nil:
            // Only an unexpected serve exit is a startup/runtime failure.
            // Stop and hot reload keep their existing cleanup semantics.
            select {
            case serveErr := <-routerServeErrors:
                if !reloading { err = serveErr }
            default:
            }
\t\t\t/* dae-wing start */''', 1)
        text = text.replace('\treturn nil\n}\n\nfunc newControlPlane(', '\treturn err\n}\n\nfunc newControlPlane(', 1)
    return text


def router_control_dial(text):
    begin = text.index('func (c *ControlPlane) routeDial(')
    prefix = text[:begin].replace('c.ChooseDialTarget(outboundIndex, dst, domain)', 'c.routerChooseDialTarget(ctx, outboundIndex, dst, domain)')
    return prefix + '''func (c *ControlPlane) routeDial(ctx context.Context, p *proxyDialParam) (netproxy.Conn, *proxyDialResult, error) {
    return c.routerRouteDial(ctx, p)
}
'''


def router_youtube_udp(text):
    if 'routerPreferYouTubeTCP(' in text:
        return text
    dial = '\t\t\t\treturn &DialOption{\n\t\t\t\t\t// Keep fixed-IP target'
    failure = 'if stderrors.Is(err, ob.ErrNoAliveDialer) || stderrors.Is(err, ErrEndpointFailed) {'
    if text.count(dial) != 1 or text.count(failure) != 1:
        raise ValueError("Review UDP dial selection before enabling YouTube TCP preference")
    return text.replace(dial, '''				if res.Dialer != nil && ueKey.Dst.Port() != 0 && routerPreferYouTubeTCP(isQuicInitial, realDst.Port(), domain, res.Dialer.Property()) {
					return nil, errRouterPreferYouTubeTCP
				}
''' + dial).replace(failure, 'if err == errRouterPreferYouTubeTCP || ' + failure[3:])


def router_dns_recovery(text):
    if 'c.routerDNSOverlap(' not in text:
        marker = '// Per-attempt timeout derived from request context:'
        if text.count(marker) != 1:
            raise ValueError("DNS recovery entry point no longer matches upstream")
        text = text.replace(marker, '''if routerDNSCanOverlap(ctx, upstream, primaryDialArg, data) {
		select {
		case routerDNSOverlapSlot <- struct{}{}:
			return c.routerDNSOverlap(ctx, upstream, primaryDialArg, data, 1100*time.Millisecond, routerDNSOverlapSlot)
		default:
		}
	}

	''' + marker, 1)
    if 'routerUDPBackup bool' not in text:
        marker = 'type dialArgument struct {'
        fallback = '// For tcp+udp upstream, perform immediate same-request fallback:'
        if text.count(marker) != 1 or text.count(fallback) != 1:
            raise ValueError("DNS transport selection patch no longer matches upstream")
        text = text.replace(marker, marker + '\n\trouterUDPBackup bool', 1)
        text = text.replace(fallback, '''if upstream != nil && upstream.Scheme == dns.UpstreamScheme_TCP_UDP &&
		primaryDialArg.l4proto == consts.L4ProtoStr_TCP && primaryDialArg.routerUDPBackup {
		backup := *primaryDialArg
		backup.l4proto, backup.routerUDPBackup = consts.L4ProtoStr_UDP, false
		backupCtx, cancel := context.WithTimeout(ctx, consts.DefaultDialTimeout)
		defer cancel()
		resp, backupErr := c.forwardWithDialArg(backupCtx, upstream, &backup, data)
		if backupErr != nil {
			return nil, &backup, fmt.Errorf("tcp forward failed: %w; udp fallback failed: %v", primaryErr, backupErr)
		}
		return resp, &backup, nil
	}

	''' + fallback, 1)
    if 'routerReplayFailed atomic.Bool' not in text:
        text = text.replace('type dnsControllerStore struct {', 'type dnsControllerStore struct {\n\trouterReplayFailed atomic.Bool')
    text = text.replace('c.rememberDnsKnowledge(dnsCacheBaseKey(k), v.OriginalDeadline)\n\t\tc.triggerBpfUpdateIfNeeded(v, now)',
                        'c.rememberDnsKnowledge(dnsCacheBaseKey(k), v.OriginalDeadline)\n\t\tc.routerRestoreRouting(v, now)')
    text = text.replace('primaryCtx, primaryCancel := context.WithTimeout(ctx, consts.DefaultDialTimeout)',
                        'primaryCtx, primaryCancel := context.WithTimeout(ctx, routerDNSPrimaryTimeout(ctx, upstream, primaryDialArg))', 1)
    if 'if ctx.Err() != nil { return nil, primaryDialArg, ctx.Err() }' not in text:
        text = text.replace('primaryErr := err', 'primaryErr := err\n\tif ctx.Err() != nil { return nil, primaryDialArg, ctx.Err() }', 1)
    text = text.replace('if !errors.Is(err, ErrDNSTruncated) {', 'if !errors.Is(err, ErrDNSTruncated) && !commonerrors.IsCanceledOrClosed(err) {')
    text = text.replace('func (c *DnsController) logDnsForwardFailure(upstream *dns.Upstream, dialArg *dialArgument, err error) {',
                        'func (c *DnsController) logDnsForwardFailure(upstream *dns.Upstream, dialArg *dialArgument, err error, elapsed time.Duration) {')
    begin = text.index('func (c *DnsController) logDnsForwardFailure(')
    end = text.index('\n}', begin)
    logger = text[begin:end].replace('fields := logrus.Fields{}', 'fields := logrus.Fields{"phase": "dns_forward", "elapsed_ms": elapsed.Milliseconds(), "result": routerDiagnosticResult(err)}')
    text = text[:begin] + logger + text[end:]
    if 'forwardStarted := time.Now()' not in text:
        text = text.replace('respMsg, err := entry.forwarder.ForwardDNS(ctx, data)', 'forwardStarted := time.Now()\n\t\trespMsg, err := entry.forwarder.ForwardDNS(ctx, data)\n\t\trouterLogAttempt(c.log, "dns_forward", 1, forwardStarted, err, nil)')
    text = text.replace('c.logDnsForwardFailure(upstream, dialArg, err)', 'c.logDnsForwardFailure(upstream, dialArg, err, time.Since(forwardStarted))')
    return text


def router_dns_transport(text):
    text = text.replace('func sendHttpDNS(client *http.Client,', 'func sendHttpDNS(ctx context.Context, client *http.Client,')
    text = text.replace('sendHttpDNSFunc(client,', 'sendHttpDNSFunc(ctx, client,')
    text = text.replace('http.NewRequest(http.MethodGet, serverURL.String(), nil)', 'http.NewRequestWithContext(ctx, http.MethodGet, serverURL.String(), nil)')
    text = text.replace('binary.BigEndian.PutUint16(data[0:2], 0)', 'data = append([]byte(nil), data...)\n\tbinary.BigEndian.PutUint16(data[0:2], 0)') if 'data = append([]byte(nil), data...)' not in text else text
    text = text.replace('data = append([]byte(nil), data...)', 'if len(data) < 2 { return nil, fmt.Errorf("invalid DNS request payload: too short") }\n\tdata = append([]byte(nil), data...)') if 'if len(data) < 2 { return nil, fmt.Errorf("invalid DNS request payload: too short") }' not in text else text
    text = text.replace('if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {', 'if ctx.Err() != nil { return nil, ctx.Err() }\n\tif errors.Is(err, net.ErrClosed) {')
    text = text.replace('tlsConn.Handshake()', 'tlsConn.HandshakeContext(ctx)')
    text = text.replace('tls.Client(&netproxy.FakeNetConn{Conn: conn},', 'tls.Client(&routerDNSStreamConn{Conn: &netproxy.FakeNetConn{Conn: conn}},')
    text = text.replace('return &netproxy.FakeNetConn{Conn: conn}, nil', 'return &routerDNSStreamConn{Conn: &netproxy.FakeNetConn{Conn: conn}}, nil')
    text = text.replace('maxConns int\n', 'maxConns int\n\tclosed bool\n\tdone chan struct{}\n\tdialGate chan struct{}\n', 1) if 'dialGate chan struct{}' not in text else text
    text = text.replace('conns:    make([]*pipelinedConn, 0, maxConns),', 'conns:    make([]*pipelinedConn, 0, maxConns),\n\t\tdone: make(chan struct{}),\n\t\tdialGate: make(chan struct{}, 1),') if 'done: make(chan struct{})' not in text else text
    begin, end = text.index('func (p *connPool) get('), text.index('func (p *connPool) pruneClosedLocked(')
    text = text[:begin] + 'func (p *connPool) get(ctx context.Context) (*pipelinedConn, error) { return p.routerGet(ctx) }\n\n' + text[end:]
    begin, end = text.index('func (p *connPool) close('), text.index('// lazyConnPool provides')
    text = text[:begin] + 'func (p *connPool) close() error { return p.routerClose() }\n\n' + text[end:]
    text = text.replace('l.pool.Store(p)\n\t})', 'l.pool.Store(p)\n\t})\n\tif l.closed.Load() {\n\t\tif v := l.pool.Load(); v != nil { _ = v.(*connPool).close() }\n\t\treturn nil\n\t}') if 'if v := l.pool.Load(); v != nil { _ = v.(*connPool).close() }' not in text else text
    text = text.replace('for range 2 {\n\t\tpc, err := d.getPConn(ctx)', 'for range 2 {\n\t\tif err := ctx.Err(); err != nil { return nil, err }\n\t\tpc, err := d.getPConn(ctx)')
    text = text.replace('badConn := false\n\tdefer func() {\n\t\tif !badConn {', 'badConn := false\n\tstopCancel := routerDNSInterruptOnCancel(ctx, conn)\n\tdefer func() {\n\t\tstopCancel()\n\t\tif !badConn && ctx.Err() != nil { udpPool.discard(conn); badConn = true }\n\t\tif !badConn {')
    text = text.replace('_ = pc.conn.Close()', '_ = pc.conn.SetDeadline(time.Now())\n\t\t_ = pc.conn.Close()') if '_ = pc.conn.SetDeadline(time.Now())' not in text else text
    marker = '\t// Allocate ID using bitmap allocator'
    if 'stopCancel := routerDNSInterruptOnCancel(ctx, pc.conn)' not in text:
        text = text.replace(marker, '\tstopCancel := routerDNSInterruptOnCancel(ctx, pc.conn)\n\tdefer stopCancel()\n\n' + marker)
    text = text.replace('pc.writeMu.Unlock()\n\n\tif err != nil {', 'pc.writeMu.Unlock()\n\tif ctx.Err() != nil { pc.Close(); return nil, ctx.Err() }\n\n\tif err != nil {')
    if 'routerWSWaiters *atomic.Int32' not in text:
        marker = 'type connPool struct {'
        begin = text.index('func (d *DoTCP) getPool()')
        end = text.index('\n}', begin)
        body = text[begin:end]
        if body.count('return newConnPool(') != 1 or not body.endswith('\t})') or text.count(marker) != 1:
            raise ValueError("DNS pool patch no longer matches upstream")
        body = body.replace('return newConnPool(', 'p := newConnPool(')
        text = text[:begin] + body[:-3] + '''		if d.dialArgument.routerUDPBackup {
			p.routerWSWaiters = new(atomic.Int32)
		}
		return p
	})''' + text[end:]
        text = text.replace(marker, marker + '\n\trouterWSWaiters *atomic.Int32', 1)
    text = replace_go_function(text, 'func (d *DoQ) ForwardDNS(', '\treturn d.routerForwardDNS(ctx, data)')
    for kind in ('DoTCP', 'DoTLS'):
        text = replace_go_function(text, f'func (d *{kind}) ForwardDNS(', '\treturn routerForwardPipeline(ctx, data, d.getPConn)')
    text = text.replace('c, e := quic.DialEarly(ctx, fakePkt, udpAddr, tlsCfg, cfg)\n\t\t\treturn c, e',
                        'return routerQUICDial(ctx, conn, fakePkt, udpAddr, tlsCfg, cfg)')
    text = text.replace('qc, err := quic.DialEarly(ctx, fakePkt, addr, tlsCfg, nil)\n\tif err != nil {\n\t\t_ = conn.Close() // Ensure underlying connection is closed\n\t\treturn nil, err\n\t}\n\treturn qc, nil',
                        'return routerQUICDial(ctx, conn, fakePkt, addr, tlsCfg, nil)')
    text = text.replace('writeMu sync.Mutex', '''routerWrite chan struct{}
    routerMu sync.Mutex
    routerRetiring bool
    routerAbandoned [dnsPipelineMaxIDs]bool
    routerAbandonedCount int''')
    if 'routerWrite: make(chan struct{}, 1)' not in text:
        text = text.replace('idAlloc: newIdBitmap(),', 'idAlloc: newIdBitmap(),\n\t\trouterWrite: make(chan struct{}, 1),')
    text = replace_go_function(text, 'func (pc *pipelinedConn) RoundTrip(', '\treturn pc.routerRoundTrip(ctx, data)')
    begin = text.index('\t\tfor i := range pc.pending {', text.index('func (pc *pipelinedConn) closeWithErr(')) if '\t\tfor i := range pc.pending {' in text else -1
    if begin >= 0:
        end = text.index('\n\t\t}', begin) + len('\n\t\t}')
        text = text[:begin] + '\t\tpc.routerClosePending()' + text[end:]
    begin = text.index('\t\tif respMsg.Id < dnsPipelineMaxIDs {') if '\t\tif respMsg.Id < dnsPipelineMaxIDs {' in text else -1
    if begin >= 0:
        end = text.index('\n\t\t}', begin) + len('\n\t\t}')
        text = text[:begin] + '\t\tpc.routerDeliver(respMsg)' + text[end:]
    return text


def replace_go_function(text, signature, body):
    begin = text.index(signature)
    brace = text.index(' {', begin) + 2
    end = text.index('\n}', brace)
    return text[:brace] + '\n' + body + text[end:]


def router_apply_transactions(text):
    if 'routerFixedGroupMembersError{g.ID, len(sNodes)}' not in text:
        text = text.replace('for g, sNodes := range mGroupNode {', 'for g, sNodes := range mGroupNode {\n        if g.Policy == "fixed" && len(sNodes) != 1 { return 0, routerFixedGroupMembersError{g.ID, len(sNodes)} }', 1)
        begin = text.index('\t\t// fiexed group cannot have more than one node.')
        end = text.index('\t\t// Node names to filter.', begin)
        text = text[:begin] + text[end:]
    text = text.replace('d.Model(&sys).Association("RunningGroups").Replace(groups)',
                        'routerRecordRunningGroups(d, sys.ID, groups)')
    if 'defer routerApplyResult(&err)' not in text:
        text = text.replace('defer runLock.Unlock()',
                            'defer runLock.Unlock()\n    defer routerApplyResult(&err)', 1)
    if 'routerApplyReload(' in text:
        return text
    begin = text.index('func Run(d *gorm.DB, noLoad bool)')
    prefix, run = text[:begin], text[begin:]
    run = run.replace('the last request didn\'t complete; make a cup of tea and take a break',
                      '正在应用或启停代理，请等待当前操作完成后再试')
    run = run.replace('defer runLock.Unlock()', '''defer runLock.Unlock()
    requestCtx := d.Statement.Context
    ctx, cancel := routerApplyContext(requestCtx)
    defer cancel()
    if err = requestCtx.Err(); err != nil { return 0, err }''', 1)
    begin = run.index('\t\tch := make(chan error)')
    end = run.index('\n\t\tif err != nil', begin)
    run = run[:begin] + '\t\terr = routerApplyReload(requestCtx, ctx, dae.EmptyConfig)' + run[end:]
    run = run.replace('// Running -> false', '''// No database transaction spans a core operation.
        d = db.BeginTx(ctx)
        if d.Error != nil { return 0, d.Error }
        defer db.FinishTransaction(d, &err)
        // Running -> false''', 1)
    run = run.replace('//// Run selected global+dns+routing.', '''// Read a consistent snapshot, then release it before waiting for the core.
    // Later edits stay pending and are detected by the captured versions.
    d = db.BeginReadOnlyTx(requestCtx)
    if d.Error != nil { return 0, d.Error }
    defer d.Rollback()
    //// Run selected global+dns+routing.''', 1)
    begin = run.index('\tchReloadCallback := make(chan error)')
    end = run.index('\n\tif errReload != nil', begin)
    run = run[:begin] + '''if err = d.Commit().Error; err != nil { return 0, err }
    errReload := routerApplyReload(requestCtx, ctx, c)''' + run[end:]
    run = run.replace('// Save running status', '''// Persist only the successfully loaded snapshot, in a new short transaction.
    // Never write current edits back over the captured running versions.
    d = db.BeginTx(ctx)
    if d.Error != nil { return 0, d.Error }
    defer db.FinishTransaction(d, &err)
    // Save running status''', 1)
    return prefix + run


def router_bootstrap(text):
    if 'routerPickDNSCandidate(dnsUpstream,' not in text:
        marker = 'bestCandidate = pickBetterDnsDialerCandidate(bestCandidate, candidate)\n\t\t\tif bestCandidate.latency == 0 {'
        if text.count(marker) != 1:
            raise ValueError("DNS candidate patch no longer matches upstream")
        text = text.replace(marker, '''bestCandidate = routerPickDNSCandidate(dnsUpstream, bestCandidate, candidate)
			if bestCandidate.latency == 0 && !routerCheckDNSStream(dnsUpstream, bestCandidate) {''', 1)
    text = replace_go_function(text, 'func (c *ControlPlane) resolveIp46WithBootstrapResolvers(',
                               '\treturn c.routerResolveBootstrap(ctx, host, network, race, resolve)')
    text = text.replace('\t"github.com/daeuniverse/outbound/protocol/direct"\n', '')
    marker = 'func (c *ControlPlane) Serve(readyChan chan<- bool, listener *Listener) (err error) {'
    if 'routerOwnServingListener(c.ctx, listener)' not in text:
        text = text.replace(marker, marker + '''
    owned, releaseListener, listenerErr := routerOwnServingListener(c.ctx, listener)
    if listenerErr != nil { select {case readyChan <- false: default:}; return listenerErr }
    defer releaseListener()
    listener = owned
''', 1)
    return text


def router_domain_capacity(text):
    text = text.replace('\t"runtime"\n', '\t"runtime"\n\t"slices"\n', 1)
    return text.replace('nextPattern:', '''\t// A suffix creates at most two trie keys. Avoid copying the growing
	// pointer slice under the GC write barrier for large geosite groups.
	switch typ {
	case consts.RoutingDomainKey_Full:
		n.toBuildTrie[bitIndex] = slices.Grow(n.toBuildTrie[bitIndex], len(patterns))
	case consts.RoutingDomainKey_Suffix:
		n.toBuildTrie[bitIndex] = slices.Grow(n.toBuildTrie[bitIndex], 2*len(patterns))
	}
nextPattern:''', 1)


def router_trie_queue(text):
    text = text.replace('\t"sort"', '\t"slices"\n\t"sort"', 1)
    text = text.replace('\t"github.com/daeuniverse/dae/common"\n', '', 1)
    text = text.replace('keys = common.Deduplicate(keys)\n\tsort.Strings(keys)', '''keys = slices.Clone(keys)
	sort.Strings(keys)
	keys = slices.Compact(keys)
	if len(keys) == 0 {
		return nil, fmt.Errorf("empty trie")
	}''', 1)
    # Each queued range contains at least one key. After removing the parent,
    # its children are disjoint from one another and every remaining range.
    # Only the storage index wraps. Node numbers in the bitmaps never wrap.
    text = text.replace('queue := []qElt{{0, len(keys), 0}}', '''// Pending ranges are nonempty and disjoint, so at most len(keys)
	// slots are live even for a trie with millions of prefix nodes.
	queue := make([]qElt, len(keys))
	queue[0] = qElt{0, len(keys), 0}
	nextID := 1''', 1)
    text = text.replace('i < len(queue); i++ {\n\t\telt := queue[i]',
                        'i < nextID; i++ {\n\t\telt := queue[i%len(queue)]', 1)
    text = text.replace('queue = append(queue, qElt{frm, j, elt.col + 1})',
                        'queue[nextID%len(queue)] = qElt{frm, j, elt.col + 1}\n\t\t\tnextID++', 1)
    if 'queue[i%len(queue)]' not in text or 'nextID++' not in text:
        raise ValueError('Review changed trie queue')
    return text


def router_udp_pool_test(text):
    begin = text.index('func TestDoUDPForwardDNSPoolSaturationFailsFast(')
    end = text.index('\nfunc ', begin)
    test = text[begin:end]
    # A context deadline may retire the socket; a real dialer creates a new
    # one. The old fixture returned the same already-closed object on redial.
    test = test.replace('dialCalls.Add(1)\n\t\t\treturn timeoutConn, nil',
                        'if dialCalls.Add(1) == 1 { return timeoutConn, nil }\n\t\t\treturn &deadlineTimeoutUpstreamConn{serverAddr: serverAddr}, nil')
    test = test.replace('if got := dialCalls.Load(); got != 1 {\n\t\tt.Fatalf("dial calls after timed-out reuse = %d, want 1", got)',
                        'if got := dialCalls.Load(); got < 1 || got > 2 {\n\t\tt.Fatalf("dial calls after timeout/recovery = %d, want one reuse or one replacement", got)')
    return text[:begin] + test + text[end:]


def _prepare_in_place(root):
    target = root / "graphql/service/subscription"
    source = target / "mutation_utils.go"
    text = source.read_text(encoding="utf-8")
    manifest = root / ".daed-openwrt-prepare.json"
    previous = json.loads(manifest.read_text()) if manifest.exists() else {}
    digest = lambda value: hashlib.sha256(value).hexdigest()
    module = root / "go.mod"
    module_text = module.read_text(encoding="utf-8")
    expected_module = previous.get("go.mod", "1d01ba984081f43bbbea370c8c63af2cc698a8076d2043e021d66ef3a40c1887")
    if digest(module_text.encode()) != expected_module:
        raise ValueError("Unknown backend source: go.mod; refusing to overwrite it")
    if not re.search(r'^\s*gopkg.in/yaml.v3 v3.0.1\s*$', module_text, re.M):
        # This exact small YAML decoder is already pinned by dae-core and in
        # go.sum. Declare its direct use without upgrading the dependency graph.
        module_text = module_text.replace("require (\n", "require (\n\tgopkg.in/yaml.v3 v3.0.1\n", 1)
    module.write_text(module_text, encoding="utf-8", newline="\n")
    marker = "// OpenWrt subscription transport: prepared by openwrt/prepare-wing.py.\n"
    if text.startswith(marker):
        if previous.get("mutation_utils.go") != digest(text.encode()):
            raise ValueError("Prepared wing source was edited; refusing to overwrite it")
    else:
        if hashlib.sha256(text.encode()).hexdigest() != ORIGINAL:
            raise ValueError("Pinned wing subscription source differs; review before applying router additions")
        text = text.replace('"net/http"', '"net/http"\n\t"net/http/cookiejar"\n\t"net/url"\n\t"encoding/json"')
        text = text.replace("func fetchLinks(", "func fetchLinksDirect(", 1)
        text = text.replace("c := http.Client{", "jar, _ := cookiejar.New(nil)\n\tc := http.Client{\n\t\tJar: jar,", 1)
        text = text.replace('if err != nil {\n\t\treturn nil, err\n\t}\n\treq.Header.Set', 'if err != nil {\n\t\treturn nil, fmt.Errorf("invalid subscription URL")\n\t}\n\treq.Header.Set', 1)
        text = text.replace('resp, err = c.Do(req)\n\tif err != nil {\n\t\treturn nil, err\n\t}', '''resp, err = c.Do(req)
	if err != nil {
		// net/http wraps errors with the complete credential-bearing URL.
		var urlError *url.Error
		if errors.As(err, &urlError) {
			if errors.Is(urlError.Err, dae.ErrControlPlaneNotInit) { return nil, dae.ErrControlPlaneNotInit }
			return nil, fmt.Errorf("subscription connection, redirect or TLS verification failed")
		}
		return nil, err
	}
	defer resp.Body.Close()''', 1)
        text = text.replace('return nil, fmt.Errorf("failed to fetch link: %v", resp.Status)', '''// Only identify the known code; never return the provider's free-form body.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var failure struct { Code string `json:"code"` }
		if json.Unmarshal(body, &failure) == nil && failure.Code == "AUTH_FAIL" {
			return nil, fmt.Errorf("subscription HTTP %d AUTH_FAIL: the subscription provider rejected this download exit", resp.StatusCode)
		}
		return nil, fmt.Errorf("subscription HTTP %d", resp.StatusCode)''', 1)
        text = text.replace('\n\tdefer resp.Body.Close()\n\tb, err = io.ReadAll(resp.Body)', '\n\tb, err = io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))', 1)
        text = text.replace('\n\t// Resolve node links.', '\n\tif len(b) > 4<<20 { return nil, fmt.Errorf("subscription response exceeds 4 MiB") }\n\n\t// Resolve node links.', 1)
        text = marker + text
        source.write_text(text, encoding="utf-8", newline="\n")
    # Carry successful-response metadata only for a new import; updates keep names.
    text = text.replace("func fetchLinksDirect(subscriptionLink string)", "func fetchLinksDirect(subscriptionLink string, names ...*string)")
    text = text.replace("timeout/2)", "timeout/2, names...)")
    text = text.replace("transport http.RoundTripper, timeout time.Duration)", "transport http.RoundTripper, timeout time.Duration, names ...*string)")
    begin, end = text.index("func _fetchLinks("), text.index("func Import(")
    fetch = text[begin:end]
    if "detectedSubscriptionName(resp.Header" not in fetch:
        fetch = fetch.replace("\treturn links, nil", "\tif len(names) > 0 && names[0] != nil { *names[0] = detectedSubscriptionName(resp.Header, subscriptionLink) }\n\treturn links, nil", 1)
        text = text[:begin] + fetch + text[end:]
    text = text.replace("links, err := fetchLinks(argument.Link)", "var detectedName string\n\tlinks, err := fetchLinks(argument.Link, &detectedName)")
    if "argument.Tag = &detectedName" not in text:
        text = text.replace("\t/// Create a subscription model.", '\tif argument.Tag == nil && detectedName != "" { argument.Tag = &detectedName }\n\t/// Create a subscription model.')
    begin, end = text.index("func UpdateById("), text.index("\nfunc Remove(")
    text = text[:begin] + '''func UpdateById(ctx context.Context, subId uint) (*db.Subscription, error) {
    return updateSubscriptionSafely(ctx, subId)
}
''' + text[end:]
    text = text.replace('func fetchLinksDirect(subscriptionLink string, names ...*string) (links []string, err error) {', '''func fetchLinksDirect(subscriptionLink string, names ...*string) ([]string, error) {
    return fetchLinksDirectContext(context.Background(), subscriptionLink, names...)
}

func fetchLinksDirectContext(ctx context.Context, subscriptionLink string, names ...*string) (links []string, err error) {''')
    text = text.replace('_fetchLinks(subscriptionLink,', '_fetchLinksContext(ctx, subscriptionLink,')
    text = text.replace('func _fetchLinks(subscriptionLink string, transport http.RoundTripper, timeout time.Duration, names ...*string) (links []string, err error) {', '''func _fetchLinks(subscriptionLink string, transport http.RoundTripper, timeout time.Duration, names ...*string) ([]string, error) {
    return _fetchLinksContext(context.Background(), subscriptionLink, transport, timeout, names...)
}

func _fetchLinksContext(ctx context.Context, subscriptionLink string, transport http.RoundTripper, timeout time.Duration, names ...*string) (links []string, err error) {''')
    text = text.replace('http.NewRequest("GET", subscriptionLink, nil)', 'http.NewRequestWithContext(ctx, "GET", subscriptionLink, nil)')
    # Detect the document format before extracting links. Scanning arbitrary
    # YAML/HTML for :// can turn DNS/help URLs into fake proxy nodes.
    if 'links, err = decodeSubscriptionPayload(b)' not in text and 'links, err = decodeSubscriptionPayloadContext(ctx, b)' not in text:
        begin, end = text.index('\t// Resolve node links.'), text.index('\n\tif len(names)', text.index('\t// Resolve node links.'))
        text = text[:begin] + '\tlinks, err = decodeSubscriptionPayload(b)\n\tif err != nil { return nil, err }\n' + text[end:]
    text = text.replace('\n\t"github.com/daeuniverse/dae/common/subscription"', '')
    if 'hasAnyCandidate := false' in text:
        begin, end = text.index('\thasAnyCandidate := false'), text.index('\n\treturn &ImportResult{')
        text = text[:begin] + '''\tfor _, candidate := range result {
        if candidate.Error != nil { return nil, fmt.Errorf("订阅节点保存失败，未导入该订阅；请重试。") }
    }
''' + text[end:]
    text = replace_go_function(text, 'func fetchLinksDirectContext(', '''
    links, directError := _fetchLinksContext(ctx, subscriptionLink, http.DefaultTransport, 5*time.Second, names...)
    if directError == nil || isSubscriptionContentError(directError) { return links, directError }
    if ctx.Err() != nil { return nil, ctx.Err() }
    links, routeError := _fetchLinksContext(ctx, subscriptionLink, dae.HttpTransport, 5*time.Second, names...)
    if routeError == nil { return links, nil }
    if isSubscriptionContentError(routeError) { return nil, routeError }
    if errors.Is(routeError, dae.ErrControlPlaneNotInit) { return nil, directError }
    return nil, fmt.Errorf("%v (direct); %w (route)", directError, routeError)
''')
    text = text.replace('// Retry with dae routing.', 'if ctx.Err() != nil { return nil, ctx.Err() }\n\t\t// Retry with dae routing.') if 'if ctx.Err() != nil' not in text else text
    text = text.replace('links, err := fetchLinks(argument.Link, &detectedName)', 'links, err := fetchLinksContext(c.Statement.Context, argument.Link, &detectedName)')
    # A scheduler must read the committed new row; changing it before commit
    # reads old cron settings and can replace a healthy job on a failed save.
    begin, end = text.index('func Remove('), text.index('func Tag(')
    removal = text[begin:end].replace(TRANSACTION_DEFER, 'defer tx.Rollback()')
    if 'if err = tx.Commit().Error' not in removal:
        removal = removal.replace('\tfor _, id := range ids {', '\tif err = tx.Commit().Error; err != nil { return 0, err }\n\n\tfor _, id := range ids {')
    # A previously prepared copy may already use the shared transaction defer.
    removal = removal.replace('defer db.FinishTransaction(tx, &err)', 'defer tx.Rollback()')
    text = text[:begin] + removal + text[end:]
    begin = text.index('func UpdateCron(')
    cron = text[begin:]
    cron = cron.replace(TRANSACTION_DEFER, 'defer tx.Rollback()')
    if 'schedulerCtx, cancel := context.WithTimeout' not in cron:
        cron = cron.replace('// Update scheduler\n', '// Update scheduler only after a successful commit.\n\tif err = tx.Commit().Error; err != nil { return nil, err }\n\tschedulerCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)\n\tdefer cancel()\n')
        cron = cron.replace('AddUpdateScheduler(ctx, id)', 'AddUpdateScheduler(schedulerCtx, id)')
    text = router_transactions(text[:begin]) + cron
    text = text.replace('links, err = decodeSubscriptionPayload(b)', 'links, err = decodeSubscriptionPayloadContext(ctx, b)')
    text = text.replace('links, err := fetchLinksContext(c.Statement.Context, argument.Link, &detectedName)', 'dnsContext, nodeDNS := captureNodeDNS(c.Statement.Context)\n\tlinks, err := fetchLinksContext(dnsContext, argument.Link, &detectedName)')
    text = re.sub(r'\n[ \t]*NodeDNS:\s*nodeDNS.value,', '', text)
    text = re.sub(r'(Info:\s*"", // not supported yet)', r'\1\n\t\tNodeDNS: nodeDNS.value,', text)
    source.write_text(text, encoding="utf-8", newline="\n")
    generated = {"mutation_utils.go": digest(text.encode()), "go.mod": digest(module_text.encode())}
    for name in ("subscription_transport.go", "subscription_transport_test.go", "subscription_name.go", "subscription_name_test.go", "subscription_update.go", "subscription_update_test.go", "subscription_parse.go", "subscription_parse_test.go"):
        destination = target / name
        data = (HERE / "wing" / name).read_bytes()
        if destination.exists() and destination.read_bytes() != data and previous.get(name) != digest(destination.read_bytes()):
            raise ValueError("Refusing to overwrite different backend addition: " + name)
        shutil.copyfile(HERE / "wing" / name, destination)
        generated[name] = digest(data)
    # Keep latency fixes in the release source, without changing submodule pins.
    patches = {
        "dae-core/pkg/trie/trie.go": ("cfb5433268b7a6bcceff011512b34fc08d155b7a78a475d4d8c69b1fc9e82472", router_trie_queue),
        "dae-core/component/routing/domain_matcher/ahocorasick_slimtrie.go": ("fb3fb64d7281339a2f67951034e95b7e47a557fc9a6897691945a64e7e227ece", router_domain_capacity),
        "Makefile": ("2254205298ada7665179a0943f90db3b9067e76b66bbc41046f315d234aaab58", router_bundle),
        "dae-core/control/kern/tproxy.c": ("bf167e21a8ee8105a7662657b0eb578197e5044bbed28cfccd34b705b2f0ac4c", router_kernel_dns_health),
        "graphql/service/config/global/schema.go": ("59e3eaee0ef6afd910b2d960c89f11b6d5fa7a4d5112de0f51cb08898cf7c5e1", lambda value: value.replace('structField := t.Field(i)', 'structField := t.Field(i)\n\t\tif structField.Name == "NailinkNodeDNS" {\n\t\t\tcontinue\n\t\t}')),
        "dae/flat_desc.go": ("ba276d448f769d1c537274cbed6f159549048cff6ebf5e59c4ac89639357c39f", lambda value: value.replace('mapping := section.Tag.Get("mapstructure")', 'mapping := section.Tag.Get("mapstructure")\n\t\tif mapping == "nailink_node_dns" { continue }')),
        "db/subscription.go": ("31a09ad8bab7dfe4d5c73d325ee3f05b09d24ecca7e67742f192cb2390f9f397", lambda value: value.replace('type Subscription struct {', 'type Subscription struct {\n\tNodeDNS string `gorm:"not null;default:\'\'"`')),
        "db/group.go": ("99a5dde46628ff9af071eae79d55aff4b15f7b2f94e2bc856545b004717a6db0", lambda value: value.replace('type Group struct {', 'type Group struct {\n\tServiceProfile string `gorm:"not null;default:\'\'"`\n\tFallbackGroupID uint `gorm:"not null;default:0"`')),
        "db/routing.go": ("43062905529cb81b8396a9a47c40b16ea9f2d6b641440666f2d04c3ce00dcd5b", lambda value: value.replace('type Routing struct {', 'type Routing struct {\n\tPresetKey string `gorm:"not null;default:\'\'"`')),
        "dae-core/config/config.go": ("058dac3c41779973108d79acb33eb7fe57a3d3f060da5b415e9c9fcb5995007b", lambda value: value.replace('type Global struct {', 'type Global struct {\n\tNailinkNodeDNS string `mapstructure:"nailink_node_dns"`')),
        "webrender/webrender.go": ("24edc6844f7683ef8cfc6f3e9f8a4345cd9527c9725cbfe4b0f0898a455f5dc9", lambda value: value.replace('statigz.FileServer(webFS.', 'routerFileServer(webFS.', 1)),
        "graphql/service/config/mutation_utils.go": ("f57a5aa16fec110ff2906046aed26897d7ca22308200a45d85394602ab8113c3", router_transactions),
        "graphql/service/dns/mutation_utils.go": ("229f064ba7f4004f1bbdf2c0494f0cffc7cfd57c4c692c0e0f00b704351a1e89", router_transactions),
        "graphql/service/routing/mutation_utils.go": ("651bbbccbf1288da50dfffce15f70ae02434ac1b84be423574f54a382798c2a7", router_transactions),
        "graphql/service/group/mutation_utils.go": ("e4cd1987cdeb9b0bfbb93c17c51c0d38fbbb5ba80fe8e18cc028edebdc0a9120", router_transactions),
        "graphql/service/node/mutation_utils.go": ("0f0fcfb9b102f72b907be4981700db4379d6d4ed5f610d0864ab49e8ace2c5fd", router_transactions),
        "cmd/run.go": ("40511c13085d052870c5688199287ee5ae8285e8a61e6be628cb7fe6315d8566", router_auth),
        "dae/run.go": ("748a95abac2a3dda0741da10d8278cd1dd8e792061d3a0f02f0fab08dcb6e233", router_lifecycle),
        "dae/httpclient.go": ("ea4b8ec3cabf79d8d08c74931c7ed8877df7eae8da4855b73ccc2cf86f2a86fd", lambda value: (HERE / "wing/httpclient.go").read_text(encoding="utf-8")),
        "dae-core/component/interface_manager.go": ("c8a97c9851c2c21d7af3b48d1c2fc514a80e6c838dce25b9ef15888e02752d2c", lambda value: (HERE / "wing/interface_manager.go").read_text(encoding="utf-8")),
        "dae-core/control/dial.go": ("4e9948fde01eed541c5a828a83cdae8f74278ed55d95958e145bd1f113964bfe", router_control_dial),
        "dae-core/control/udp.go": ("3932b7144f11ba05c8efeefe81a80f30f347763ff8233f30bef4a937422b1737", router_youtube_udp),
        "dae-core/control/dns_control.go": ("5f57ad79f164b45f226e0acc130f2b64c1ec4f0eaae90bef6368810339dd8fb8", router_dns_recovery),
        "dae-core/control/dns_control_cache_cleanup_test.go": ("1a4521b8392d843d6c36d60fda9ed14897aa0fe056480441bef1f2f6b09c544b", router_dns_expiry_test),
        "dae-core/control/dns.go": ("c1e0bc78f71bff6ef4f15ea02f9a078a3f1d7776537578155055999a9b2b28d2", router_dns_transport),
        "dae-core/control/control_plane.go": ("8b57c9d9635aa6c764319a2263421263a52f4dfde8ac398b1d47929b71e53e76", router_bootstrap),
        "dae-core/control/dns_lifecycle_test.go": ("075d244882bb623dce5e37fae748594ee602611ffa2e2697c51d49f46026f44d", lambda value: value.replace('func(client *http.Client,', 'func(ctx context.Context, client *http.Client,')),
        "dae-core/control/dns_udp_packetconn_test.go": ("ac72b165c59e24795c4581740c5a4657c9ef7c305ef361a378124ca96517eba8", router_udp_pool_test),
        "dae-core/component/outbound/dialer/connectivity_check.go": ("7315bbb8d7a9a0bf3cecc042a3866bf8e7ab30344d4947c91492dc431f5d42d0", router_health_http),
        "dae-core/component/outbound/dialer/dialer.go": ("c6615ddf375371b1974c6d35ef8660aea8ee907fe88ebe09207560b5da5d39ad", router_health_dialer),
        "dae-core/component/outbound/dialer/register.go": ("59aa07ff1a3bf7c7dd38353091c3e9cdb2510f256e02e327c1fc768ef4e3ca99", lambda value: value.replace('normalizedLink := normalizeShadowTLSPluginOptions(link)\n\tbaseDialer := newDefaultNetworkDialer(direct.SymmetricDirect, gOption.SoMarkFromDae, gOption.Mptcp)', 'normalizedLink, baseDialer, err := routerProtocolOptions(normalizeShadowTLSPluginOptions(link), newDefaultNetworkDialer(direct.SymmetricDirect, gOption.SoMarkFromDae, gOption.Mptcp), gOption.UDPHopInterval)\n\tif err != nil { return nil, err }', 1)),
        "dae-core/common/subscription/subscription.go": ("c48c3a14937aac13fde5d10af24e6d5774c6b5d2f09f8f23872201c06dcdd05f", lambda value: value.replace('url.Values{"plugin": []string{server.PluginOpts}}.Encode()', 'routerSIP008Plugin(server.Plugin, server.PluginOpts)', 1)),
        "dae/runtime.go": ("582676a55373d44220dced8552f094482d7d35a423d13de98ae0865cbe687062", lambda value: (HERE / "wing/runtime.go").read_text(encoding="utf-8")),
        "graphql/service/general/schema.go": ("5b66599b679b3a510446f1afd6bd00b8008839ac3fc3ecf025dc9dbe2795f842", lambda value: value.replace('type RuntimeOverview {\n  updatedAt: Time!', 'type RuntimeOverview {\n  updatedAt: Time!\n  connectionsAt: Time\n  totalsAt: Time', 1)),
        "graphql/service/node/latency_mutation_utils.go": ("b7e722f4c24dd9606fceaf310daf285b30b8d878413ca20702970ef3b4ca805d", lambda value: (HERE / "wing/node_latency.go").read_text(encoding="utf-8")),
        "graphql/service/node/latency_resolver.go": ("afdc8eb89632429bfa0ee7106af06ee2176993ca889adb125c816bcf9b57a64b", lambda value: (HERE / "wing/node_latency_resolver.go").read_text(encoding="utf-8")),
        "graphql/service/node/schema.go": ("00484e6a38c9de8dd7cd1b2c4ab179b0ec70cba4dbae54276bbfa2913308d56f", lambda value: value.replace('message: String\n}', 'message: String\n\tsource: String!\n\tsteadyMs: Int\n}')),
        "db/node_utils.go": ("39135decd67366098a5d99b46389fbbbfd47406a0fe39fffec2f71fedbccf2b2", router_node_model),
        "graphql/service/node/latency_cache.go": ("4d4fd03249c617bcc9fccb508dbc2d567fa74557dd5900ee046cbf307ff64831", lambda value: value.replace('if err := refreshLatencyCacheIfNeeded(ctx); err != nil {\n\t\treturn nil, err\n\t}', '// Reading results must never start network probes.')),
        "graphql/mutation.go": ("90a8f23ac625f2d3adf79f7f236d40b6529e2857028cc5ed02f02c0e111ee8ef", lambda value: value.replace('TestNodeLatencies(args *struct', 'TestNodeLatencies(ctx context.Context, args *struct').replace('node.TestLatencies(context.TODO(), args.IDs)', 'node.TestLatencies(ctx, args.IDs)')),
        "graphql/root_schema.go": ("e9cf4836080bf087a0ddba58ed9596abc6e020e437c828d5f718932906b3bef0", lambda value: value.replace('type Mutation {', '''type NodeUdpTest {
    id: ID!
    latencyMs: Int
    alive: Boolean!
    testedAt: Time!
    message: String
    target: String!
}
type Mutation {
    testNodeUDP(id: ID!): NodeUdpTest! @hasRole(role: ADMIN)
    activateGeodata(target: String!, previous: String!): Int! @hasRole(role: ADMIN)''', 1)),
    }
    for relative, (original, transform) in patches.items():
        destination = root / relative
        data = destination.read_bytes()
        if digest(data) == original:
            data = transform(data.decode()).encode()
        elif previous.get(relative) != digest(data):
            raise ValueError("Unknown backend source; refusing to overwrite: " + relative)
        elif relative in ("graphql/service/node/latency_mutation_utils.go", "graphql/service/node/latency_resolver.go", "dae/runtime.go", "dae/httpclient.go", "dae-core/component/interface_manager.go"):
            replacement = {"latency_mutation_utils.go": "node_latency.go", "latency_resolver.go": "node_latency_resolver.go"}.get(relative.split("/")[-1], relative.split("/")[-1])
            data = (HERE / "wing" / replacement).read_bytes()
        elif relative in ("cmd/run.go", "dae/run.go") or transform in (router_bundle, router_node_model, router_transactions, router_control_dial, router_dns_recovery, router_dns_transport, router_bootstrap, router_udp_pool_test, router_dns_expiry_test, router_health_http, router_health_dialer):
            data = transform(data.decode()).encode()
        destination.write_bytes(data)
        generated[relative] = digest(data)
    # Additive changes must also upgrade a previously prepared working copy.
    for relative in ("graphql/service/config/mutation_utils.go", "graphql/service/group/mutation_utils.go", "graphql/service/node/schema.go"):
        destination = root / relative
        value = destination.read_text(encoding="utf-8")
        if relative.endswith("config/mutation_utils.go") and 'db.NodeDNSForNodes(d, nodeModels)' not in value:
            value = value.replace('// Fill in node section.', '''// Fill in node section.
    nodeModels := make([]db.Node, 0, len(nodes))
    for _, n := range nodes { nodeModels = append(nodeModels, *n.dbNode) }
    c.Global.NailinkNodeDNS, err = db.NodeDNSForNodes(d, nodeModels)
    if err != nil { return 0, err }
''')
        if relative.endswith("group/mutation_utils.go"):
            value = replace_go_function(value, 'func AddNodes(', (HERE / 'wing/group_add_nodes.txt').read_text(encoding='utf-8'))
            if 'db.RenameGroupRoutingRefs' not in value:
                value = value.replace('q := tx.Model(&g).Update("name", name)', 'if err = db.RenameGroupRoutingRefs(tx, g.Name, name); err != nil { return 0, err }\n\tq := tx.Model(&g).Update("name", name)', 1)
            start = value.index('func Rename(')
            end = value.index('func Remove(', start)
            rename = value[start:end].replace('if q.Error != nil {\n\t\treturn 0, err', 'if q.Error != nil {\n\t\treturn 0, q.Error')
            if 'changed := g.Name != name' not in rename:
                rename = rename.replace('q := tx.Model(&g).Update("name", name)', 'changed := g.Name != name\n\tq := tx.Model(&g).Update("name", name)')
            rename = rename.replace('if q.Statement.Changed() {', 'if changed {')
            value = value[:start] + rename + value[end:]
        if relative.endswith("config/mutation_utils.go"):
            value = router_apply_transactions(value)
            if 'nodes, err = serviceFallbackNodes' not in value:
                value = value.replace('nodes = deduplicateNodes(nodes)', 'nodes, err = serviceFallbackNodes(d, groups, nodes)\n\tif err != nil { return 0, err }\n\tnodes = deduplicateNodes(nodes)', 1)
        if relative.endswith("node/schema.go") and 'steadyMs: Int' not in value:
            value = value.replace('source: String!', 'source: String!\n    steadyMs: Int')
        destination.write_text(value, encoding="utf-8", newline="\n")
        generated[relative] = digest(value.encode())
    register_file = root / "dae-core/component/outbound/dialer/register.go"
    register_text = register_file.read_text(encoding="utf-8")
    if 'routerChainDialer(ctx' not in register_text:
        start = 'normalizedLink, baseDialer, err := routerProtocolOptions'
        register_text = register_text.replace(start, '''if routerIsTwoHopLink(link) {
		return routerChainDialer(ctx, gOption, iOption, link, subscriptionTag, proxyCache)
	}
	return routerSingleHopDialer(ctx, gOption, iOption, link, subscriptionTag, proxyCache, false)
}

func routerSingleHopDialer(ctx context.Context, gOption *GlobalOption, iOption InstanceOption, link, subscriptionTag string, proxyCache *ProxyIpCache, forceConnect bool) (*Dialer, error) {
	''' + start, 1)
    if 'routerProtocolExtraOption(normalizedLink' not in register_text:
        register_text = register_text.replace('// First, create the protocol dialer', 'extraOption, err := routerProtocolExtraOption(normalizedLink, gOption.ExtraOption)\n\tif err != nil { return nil, err }\n\t// First, create the protocol dialer', 1)
    register_text = register_text.replace('&gOption.ExtraOption, normalizedLink', '&extraOption, normalizedLink')
    register_text = re.sub(r'D\.NewNetproxyDialerFromLink\((scoped\w+), &extraOption, normalizedLink\)', r'routerChainProtocolDialer(\1, &extraOption, normalizedLink, forceConnect)', register_text)
    register_text = register_text.replace('\tD "github.com/daeuniverse/outbound/dialer"\n', '')
    register_text = register_text.replace('daeDialer := NewDialerContext(ctx, d, gOption, iOption, &p)', 'daeDialer := NewDialerContext(ctx, routerProtocolDialer(normalizedLink, d), gOption, iOption, &p)')
    register_file.write_text(register_text, encoding="utf-8", newline="\n")
    generated["dae-core/component/outbound/dialer/register.go"] = digest(register_text.encode())
    mutation_file = root / "graphql/mutation.go"
    mutation_text = mutation_file.read_text(encoding="utf-8")
    mutation_text = mutation_text.replace('ImportSubscription(args *struct', 'ImportSubscription(ctx context.Context, args *struct')
    begin, end = mutation_text.index('func (r *MutationResolver) ImportSubscription('), mutation_text.index('func (r *MutationResolver) UpdateSubscriptionLink(')
    subscription_mutations = mutation_text[begin:end].replace('db.BeginTx(context.TODO())', 'db.BeginTx(ctx)')
    subscription_mutations = subscription_mutations.replace('\ttx.Commit()', '\tif err := tx.Commit().Error; err != nil { return nil, err }')
    subscription_mutations = subscription_mutations.replace('ctx, cancel := context.WithTimeout(', 'schedulerCtx, cancel := context.WithTimeout(').replace('subscription.UpdateAll(ctx)', 'subscription.UpdateAll(schedulerCtx)')
    subscription_mutations = subscription_mutations.replace('UpdateSubscription(args *struct', 'UpdateSubscription(ctx context.Context, args *struct').replace('subscription.Update(context.TODO(), args.ID)', 'subscription.Update(ctx, args.ID)')
    mutation_text = mutation_text[:begin] + subscription_mutations + mutation_text[end:]
    mutation_text = mutation_text.replace(TRANSACTION_DEFER, 'defer db.FinishTransaction(tx, &err)')
    mutation_text = mutation_text.replace('\ttx.Commit()\n\treturn result, nil', '\tif err := tx.Commit().Error; err != nil { return nil, err }\n\treturn result, nil')
    begin, end = mutation_text.index('func (r *MutationResolver) Run('), mutation_text.index('func (r *MutationResolver) CreateDns(')
    run = '''func (r *MutationResolver) Run(ctx context.Context, args *struct { Dry bool }) (int32, error) {
    return config.Run(db.DB(ctx), args.Dry)
}

'''
    mutation_text = mutation_text[:begin] + run + mutation_text[end:]
    schema_file = root / "graphql/root_schema.go"
    schema_text = schema_file.read_text(encoding="utf-8")
    if 'connectivityStatus(' not in schema_text:
        schema_text = schema_text.replace('type Query {', 'type Query {\n    connectivityStatus(refresh: Boolean, force: Boolean): String! @hasRole(role: ADMIN)', 1)
    if 'diagnoseWebsite(' not in schema_text:
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    diagnoseWebsite(target: String!): String! @hasRole(role: ADMIN)', 1)
    if 'coreRuntimeGroups: String!' not in schema_text:
        schema_text = schema_text.replace('type Query {', 'type Query {\n    coreRuntimeGroups: String! @hasRole(role: ADMIN)', 1)
    if 'groupServices:' not in schema_text:
        schema_text = schema_text.replace('type Query {', 'type Query {\n    groupServices: String! @hasRole(role: ADMIN)\n    serviceResults(ids: [ID!]!, profile: String!): String! @hasRole(role: ADMIN)', 1)
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    ensureServicePresets(proxy: ID!, name: String!, select: Boolean!): String! @hasRole(role: ADMIN)\n    setGroupService(id: ID!, profile: String!): Int! @hasRole(role: ADMIN)\n    startServiceTest(ids: [ID!]!, profile: String!, operation: String!, force: Boolean): String! @hasRole(role: ADMIN)', 1)
    if 'stopServiceTest(' not in schema_text:
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    stopServiceTest(operation: String!): Int! @hasRole(role: ADMIN)', 1)
    if 'corePlan(target:' not in schema_text:
        schema_text = schema_text.replace('type Query {', 'type Query {\n    coreStatus: String! @hasRole(role: ADMIN)\n    corePlan(target: String!): String! @hasRole(role: ADMIN)', 1)
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    switchCore(target: String!, revision: String!, operation: String): Int! @hasRole(role: ADMIN)', 1)
    if 'activateGeodata(target:' not in schema_text:
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    activateGeodata(target: String!, previous: String!): Int! @hasRole(role: ADMIN)', 1)
    if 'activateCoreUpdate(target:' not in schema_text:
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    activateCoreUpdate(target: String!, operation: String!): Int! @hasRole(role: ADMIN)', 1)
    schema_text = schema_text.replace('switchCore(target: String!, revision: String!):', 'switchCore(target: String!, revision: String!, operation: String):')
    schema_text = schema_text.replace('corePlan(target: String!):', 'corePlan(target: String!, mode: String):')
    schema_text = schema_text.replace('switchCore(target: String!, revision: String!, operation: String):', 'switchCore(target: String!, revision: String!, operation: String, mode: String):')
    if 'coreCapabilities:' not in schema_text:
        schema_text = schema_text.replace('type Query {', 'type Query {\n    coreCapabilities: String! @hasRole(role: ADMIN)', 1)
    if 'startLatencyTest(' not in schema_text:
        schema_text = schema_text.replace('type Mutation {', 'type Mutation {\n    startLatencyTest(ids: [ID!]!, operation: String!): String! @hasRole(role: ADMIN)\n    stopLatencyTest(id: String!): Int! @hasRole(role: ADMIN)', 1)
        schema_text = schema_text.replace('type Query {', 'type Query {\n    latencyTest(id: String!, after: Int): String! @hasRole(role: ADMIN)', 1)
    schema_file.write_text(schema_text, encoding="utf-8", newline="\n")
    generated["graphql/root_schema.go"] = digest(schema_text.encode())
    mutation_file.write_text(mutation_text, encoding="utf-8", newline="\n")
    generated["graphql/mutation.go"] = digest(mutation_text.encode())
    destination = root / "graphql/service/node/router_latency_test.go"
    key = "graphql/service/node/router_latency_test.go"
    data = (HERE / "wing/node_latency_test.go").read_bytes()
    if destination.exists() and destination.read_bytes() != data and previous.get(key) != digest(destination.read_bytes()):
        raise ValueError("Unknown latency tests; refusing to overwrite")
    destination.write_bytes(data)
    generated[key] = digest(data)
    for relative, source in (
        ("webrender/router_assets.go", "web_assets.go"),
        ("webrender/router_assets_test.go", "web_assets_test.go"),
        ("db/router_transaction.go", "transaction.go"),
        ("db/router_native_node.go", "node_native_import.go"),
        ("db/router_native_node_test.go", "node_native_import_test.go"),
        ("graphql/router_transactions_test.go", "transaction_test.go"),
        ("cmd/router_http_context_test.go", "http_context_test.go"),
        ("dae/router_network_ready.go", "network_ready.go"),
        ("dae/router_geodata_update.go", "geodata_update.go"),
        ("dae/router_geodata_update_test.go", "geodata_update_test.go"),
        ("dae/router_core_manager.go", "core_manager.go"),
        ("dae/router_core_video_dns.go", "core_video_dns.go"),
        ("dae/router_core_video_dns_test.go", "core_video_dns_test.go"),
        ("dae/router_dae_serve.go", "dae_serve.go"),
        ("dae/router_dae_serve_test.go", "dae_serve_test.go"),
        ("dae/router_core_memory.go", "core_memory.go"),
        ("dae/router_core_memory_test.go", "core_memory_test.go"),
        ("dae/router_core_udp_probe_test.go", "core_udp_probe_test.go"),
        ("dae/router_core_capabilities.go", "core_capabilities.go"),
        ("dae-core/control/router_core_listener.go", "core_listener.go"),
        ("dae-core/control/router_core_listener_test.go", "core_listener_test.go"),
        ("dae/router_singbox_config.go", "singbox_config.go"),
        ("dae/router_core_node_dns.go", "core_node_dns.go"),
        ("dae/router_core_group_runtime.go", "core_group_runtime.go"),
        ("graphql/service/general/router_runtime_sample_resolver.go", "runtime_sample_resolver.go"),
        ("dae/router_service_probe.go", "service_probe.go"),
        ("graphql/service/config/router_service_presets.go", "service_presets.go"),
        ("graphql/service/config/router_service_presets_ipv6.go", "service_presets_ipv6.go"),
        ("db/router_service_group_refs.go", "service_group_refs.go"),
        ("graphql/service/node/router_service_cache.go", "node_service_cache.go"),
        ("graphql/router_service_mutations.go", "service_mutations.go"),
        ("dae/router_core_group_runtime_test.go", "core_group_runtime_test.go"),
        ("dae/router_connectivity.go", "connectivity.go"),
        ("dae/router_connectivity_test.go", "connectivity_test.go"),
        ("dae/router_performance_test.go", "performance_test.go"),
        ("dae/router_live_performance_test.go", "live_performance_test.go"),
        ("db/router_node_dns.go", "db_node_dns.go"),
        ("graphql/service/subscription/router_node_dns.go", "subscription_node_dns.go"),
        ("graphql/service/subscription/router_node_dns_test.go", "subscription_node_dns_test.go"),
        ("dae/router_mihomo_config.go", "mihomo_config.go"),
        ("dae/router_mihomo_dns.go", "mihomo_dns.go"),
        ("dae/router_mihomo_dns_transport.go", "mihomo_dns_transport.go"),
        ("dae/router_mihomo_dns_transport_test.go", "mihomo_dns_transport_test.go"),
        ("dae/router_mihomo_runtime.go", "mihomo_runtime.go"),
        ("dae/router_mihomo_test.go", "mihomo_test.go"),
        ("dae/router_chain_test.go", "chain_test.go"),
        ("dae/router_singbox_runtime.go", "singbox_runtime.go"),
        ("dae/router_core_network.go", "core_network.go"),
        ("dae/router_core_tproxy.go", "core_tproxy.go"),
        ("dae/router_core_tproxy_dns.go", "core_tproxy_dns.go"),
        ("dae/router_core_tproxy_dns_test.go", "core_tproxy_dns_test.go"),
        ("dae/router_core_tproxy_bridge.go", "core_tproxy_bridge.go"),
        ("dae/router_core_tproxy_test.go", "core_tproxy_test.go"),
        ("dae/router_core_dns_conntrack.go", "core_dns_conntrack.go"),
        ("dae/router_core_dns_conntrack_test.go", "core_dns_conntrack_test.go"),
        ("dae/router_core_overview.go", "core_overview.go"),
        ("dae/router_core_overview_test.go", "core_overview_test.go"),
        ("dae/router_core_config_test.go", "core_config_test.go"),
        ("dae/router_core_protocol_interop_test.go", "core_protocol_interop_test.go"),
        ("dae/router_core_extra_test.go", "core_extra_test.go"),
        ("dae/router_core_probe.go", "core_probe.go"),
        ("dae/router_core_probe_test.go", "core_probe_test.go"),
        ("graphql/service/node/router_core_probe.go", "node_core_probe.go"),
        ("graphql/service/node/router_test_jobs.go", "node_test_jobs.go"),
        ("graphql/service/node/router_test_jobs_test.go", "node_test_jobs_test.go"),
        ("graphql/service/node/router_service_cache_test.go", "node_service_cache_test.go"),
        ("graphql/service/config/router_service_presets_test.go", "service_presets_test.go"),
        ("graphql/service/config/router_service_presets_ipv6_test.go", "service_presets_ipv6_test.go"),
        ("dae/router_service_probe_test.go", "service_probe_test.go"),
        ("graphql/router_test_jobs.go", "test_job_mutations.go"),
        ("dae/router_core_manager_test.go", "core_manager_test.go"),
        ("dae/router_core_api_test.go", "core_api_test.go"),
        ("graphql/router_core_mutations.go", "core_mutations.go"),
        ("graphql/service/config/router_apply.go", "config_apply.go"),
        ("graphql/service/config/router_apply_test.go", "config_apply_test.go"),
        ("cmd/router_config_restore_test.go", "config_restore_test.go"),
        ("cmd/router_luci_prepare.go", "luci_prepare.go"),
        ("cmd/router_luci_prepare_test.go", "luci_prepare_test.go"),
        ("graphql/router_geodata_mutation.go", "geodata_mutation.go"),
        ("graphql/router_geodata_mutation_test.go", "geodata_mutation_test.go"),
        ("dae/router_restart_state.go", "restart_state.go"),
        ("dae/router_restart_state_test.go", "restart_state_test.go"),
        ("cmd/router_readiness_http.go", "readiness_http.go"),
        ("cmd/router_startup.go", "startup.go"),
        ("cmd/router_startup_test.go", "startup_test.go"),
        ("dae-core/component/routing/domain_matcher/router_domain_startup_test.go", "domain_startup_test.go"),
        ("graphql/router_startup.go", "startup_schema.go"),
        ("cmd/router_readiness_http_test.go", "readiness_http_test.go"),
        ("dae-core/control/router_restart_core.go", "restart_core.go"),
        ("dae-core/control/router_restart_core_test.go", "restart_core_test.go"),
        ("dae/router_network_ready_test.go", "network_ready_test.go"),
        ("dae/router_httpclient_test.go", "httpclient_test.go"),
        ("dae/router_website_diagnosis.go", "website_diagnosis.go"),
        ("dae/router_website_diagnosis_test.go", "website_diagnosis_test.go"),
        ("graphql/service/node/router_latency_cache.go", "node_latency_cache.go"),
        ("graphql/service/node/router_latency_cache_test.go", "node_latency_cache_test.go"),
        ("graphql/service/node/router_latency_option_test.go", "node_latency_option_test.go"),
        ("graphql/service/node/router_udp.go", "node_udp.go"),
        ("graphql/service/node/router_udp_test.go", "node_udp_test.go"),
        ("graphql/router_udp.go", "udp_mutation.go"),
        ("graphql/router_udp_test.go", "udp_mutation_test.go"),
        ("dae-core/component/outbound/dialer/router_protocol_compat.go", "protocol_compat.go"),
        ("dae-core/component/outbound/dialer/router_protocol_compat_test.go", "protocol_compat_test.go"),
        ("dae-core/component/outbound/dialer/router_ws_tcp.go", "ws_tcp.go"),
        ("dae-core/component/outbound/dialer/router_ws_ready.go", "ws_ready.go"),
        ("dae-core/component/outbound/dialer/router_ws_ready_test.go", "ws_ready_test.go"),
        ("dae-core/component/outbound/dialer/router_ws_tcp_test.go", "ws_tcp_test.go"),
        ("dae-core/component/outbound/dialer/router_health_http.go", "health_http.go"),
        ("dae-core/common/router_worker_probe.go", "worker_probe.go"),
        ("dae-core/component/outbound/dialer/router_health_http_test.go", "health_http_test.go"),
        ("dae-core/component/outbound/dialer/router_health_ws_test.go", "health_ws_test.go"),
        ("dae-core/component/router_interface_manager_test.go", "interface_manager_test.go"),
        ("dae-core/common/subscription/router_sip008.go", "sip008.go"),
        ("dae-core/common/subscription/router_sip008_test.go", "sip008_test.go"),
        ("graphql/service/node/router_protocol_interop_test.go", "protocol_interop_test.go"),
    ):
        destination = root / relative
        data = (HERE / "wing" / source).read_bytes()
        if destination.exists() and destination.read_bytes() != data and previous.get(relative) != digest(destination.read_bytes()):
            raise ValueError("Unknown protocol compatibility source: " + relative)
        destination.write_bytes(data)
        generated[relative] = digest(data)
    cache_file = root / "graphql/service/node/latency_cache.go"
    cache_text = cache_file.read_text(encoding="utf-8")
    if 'syncLatencyCacheCore()' not in cache_text:
        cache_text = cache_text.replace('func storeLatencyResults(results []*LatencyResolver) {\n\tnodeLatencyCache.mu.Lock()\n\tdefer nodeLatencyCache.mu.Unlock()', 'func storeLatencyResults(results []*LatencyResolver) {\n\tnodeLatencyCache.mu.Lock()\n\tdefer nodeLatencyCache.mu.Unlock()\n\tsyncLatencyCacheCore()')
    cache_text = cache_text.replace('// Reading results must never start network probes.', '// Reading results must never start network probes.\n\tbefore := latencyCacheEntriesBeforeQuery(ids)') if 'before := latencyCacheEntriesBeforeQuery(ids)' not in cache_text else cache_text
    cache_text = cache_text.replace('merged := snapshotCachedLatencyResults()', 'merged := latencyCacheForNodes(nodes, ids == nil, before)')
    cache_text = re.sub(r'for id, resolver := range runtimeResults \{\n\t\tif [^\n]+\n\t\t\tmerged\[id\] = resolver\n\t\t}\n\t}', 'mergeRuntimeLatencyResults(merged, runtimeResults)', cache_text)
    cache_file.write_text(cache_text, encoding="utf-8", newline="\n")
    generated["graphql/service/node/latency_cache.go"] = digest(cache_text.encode())
    # Shared recovery helpers apply to both real traffic and routed API dials.
    for relative, source in (
        ("dae-core/control/router_connection.go", "connection_recovery.go"),
        ("dae-core/control/router_youtube_tcp.go", "youtube_tcp.go"),
        ("dae-core/control/router_youtube_tcp_test.go", "youtube_tcp_test.go"),
        ("dae-core/control/router_connection_test.go", "connection_recovery_test.go"),
        ("dae-core/control/router_domain_first.go", "domain_first.go"),
        ("dae-core/control/router_domain_first_test.go", "domain_first_test.go"),
        ("dae-core/control/router_dns_transport.go", "dns_transport.go"),
        ("dae-core/control/router_dns_transport_test.go", "dns_transport_test.go"),
        ("dae-core/control/router_dns_stability.go", "dns_stability.go"),
        ("dae-core/control/router_dns_stability_test.go", "dns_stability_test.go"),
    ):
        destination = root / relative
        data = (HERE / "wing" / source).read_bytes()
        if destination.exists() and destination.read_bytes() != data and previous.get(relative) != digest(destination.read_bytes()):
            raise ValueError("Unknown connection recovery source: " + relative)
        destination.write_bytes(data)
        generated[relative] = digest(data)
    # Tagged socket fixtures validate the real per-plane recorders and adapter.
    # They are not compiled into release binaries and never initialize eBPF.
    for relative, source in (
        ("dae/router_runtime_test.go", "runtime_test.go"),
        ("dae-core/control/router_runtime_fixture.go", "runtime_stats_fixture.go"),
    ):
        destination = root / relative
        data = (HERE / "wing" / source).read_bytes()
        if destination.exists() and destination.read_bytes() != data and previous.get(relative) != digest(destination.read_bytes()):
            raise ValueError("Unknown runtime test fixture; refusing to overwrite: " + relative)
        destination.write_bytes(data)
        generated[relative] = digest(data)
    for source in sorted((HERE / "corelib").glob("*.go")):
        relative = "routercore/" + source.name
        destination = root / relative
        data = source.read_bytes()
        if destination.exists() and destination.read_bytes() != data and previous.get(relative) != digest(destination.read_bytes()):
            raise ValueError("Unknown core-manager shared source: " + relative)
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_bytes(data)
        generated[relative] = digest(data)
    cmd_file = root / "cmd/run.go"
    cmd_text = cmd_file.read_text(encoding="utf-8")
    begin, end = cmd_text.index('func restoreRunningState('), cmd_text.index('func shouldReload(')
    restore = cmd_text[begin:end]
    restore = restore.replace('\ttx := db.BeginTx(context.TODO())\n', '')
    restore = restore.replace('config.Run(tx, false)', 'config.Run(db.DB(context.Background()), false)')
    restore = restore.replace('\t\ttx.Rollback()\n', '').replace('\ttx.Commit()\n', '')
    restore = restore.replace('return tx.Commit().Error', 'return nil')
    cmd_text = cmd_text[:begin] + restore + cmd_text[end:]
    if 'dae.InitializeRouterCores(cfgDir)' not in cmd_text:
        cmd_text = cmd_text.replace('// Read config from --config cfgDir.', 'if err := dae.InitializeRouterCores(cfgDir); err != nil { logrus.Fatal("Core state unavailable: ", err) }\n\n\t\t\t// Read config from --config cfgDir.', 1)
    if 'config.UpgradeLegacyServiceIPv6Presets' not in cmd_text:
        if cmd_text.count('subscription.UpdateAll(context.TODO())') != 1:
            raise ValueError("Unknown preset startup sequence; review before applying")
        cmd_text = cmd_text.replace('subscription.UpdateAll(context.TODO())', '''if count, err := config.UpgradeLegacyServiceIPv6Presets(context.Background(), []string{cfgDir, cfgDir + "/geodata/current"}); err != nil {
                logrus.Warn("IPv6 preset upgrade skipped; existing routing retained")
            } else if count > 0 {
                logrus.Infof("Updated %d unedited IPv6 service preset(s)", count)
            }

            subscription.UpdateAll(context.TODO())''', 1)
    if 'if dae.RouterCoreRecovered()' not in cmd_text:
        cmd_text = re.sub(r'(func restoreRunningState\(\) (?:error|\(err error\)) \{)', r'\1\n\tif dae.RouterCoreRecovered() { return nil }', cmd_text, count=1)
    if 'beginRouterStartup(cfgDir, restoreRunningState)' not in cmd_text:
        begin = cmd_text.index('// Reload with running state.')
        end = cmd_text.index('// ListenAndServe GraphQL.', begin)
        cmd_text = (cmd_text[:begin] + 'startup := beginRouterStartup(cfgDir, restoreRunningState)\n\n\t\t\t' +
                    cmd_text[end:])
        cmd_text = cmd_text.replace('mux.HandleFunc("/health/ready", routerReadinessHandler)',
                                    'mux.HandleFunc("/health/ready", startup.readiness)', 1)
        handler = 'cors.AllowAll().Handler(&relay.Handler{Schema: schema})'
        if cmd_text.count(handler) != 1 or 'startup.readiness' not in cmd_text:
            raise ValueError("Review startup handler wiring for changed upstream")
        cmd_text = cmd_text.replace(handler, 'cors.AllowAll().Handler(startup.handler(&relay.Handler{Schema: schema}))')
    cmd_file.write_text(cmd_text, encoding="utf-8", newline="\n")
    generated["cmd/run.go"] = digest(cmd_text.encode())
    manifest.write_text(json.dumps(generated, indent=2) + "\n", encoding="utf-8", newline="\n")


def prepare(root):
    if not all((HERE / "corelib" / name).is_file() for name in ("state.go", "node.go")):
        raise ValueError("Missing shared core sources: include openwrt/corelib with the build inputs")
    # Validate/transform the small reviewed input set in isolation first. An
    # unknown edit in a late file must not leave earlier sources half updated.
    inputs = (
        "Makefile",
        "go.mod",
        "webrender/webrender.go",
        "cmd/run.go", "dae/run.go", "dae/httpclient.go", "dae/runtime.go",
        "graphql/mutation.go", "graphql/root_schema.go", "graphql/service/config/mutation_utils.go",
        "graphql/service/dns/mutation_utils.go", "graphql/service/routing/mutation_utils.go",
        "graphql/service/group/mutation_utils.go", "graphql/service/node/mutation_utils.go",
        "graphql/service/node/latency_mutation_utils.go", "graphql/service/node/latency_cache.go",
        "graphql/service/node/latency_resolver.go", "graphql/service/node/schema.go",
        "graphql/service/general/schema.go",
        "dae-core/pkg/trie/trie.go",
        "dae-core/component/routing/domain_matcher/ahocorasick_slimtrie.go",
        "db/node_utils.go",
        "db/subscription.go", "db/group.go", "db/routing.go", "dae-core/config/config.go",
        "graphql/service/config/global/schema.go", "dae/flat_desc.go",
        "graphql/service/subscription/mutation_utils.go",
        "dae-core/component/outbound/dialer/dialer.go", "dae-core/component/outbound/dialer/register.go",
        "dae-core/component/outbound/dialer/connectivity_check.go",
        "dae-core/component/interface_manager.go",
        "dae-core/control/dial.go", "dae-core/control/udp.go", "dae-core/control/dns_control.go",
        "dae-core/control/kern/tproxy.c",
        "dae-core/control/dns_control_cache_cleanup_test.go",
        "dae-core/control/dns.go", "dae-core/control/dns_lifecycle_test.go", "dae-core/control/control_plane.go",
        "dae-core/control/dns_udp_packetconn_test.go",
        "dae-core/common/subscription/subscription.go",
    )
    manifest = root / ".daed-openwrt-prepare.json"
    previous = json.loads(manifest.read_text()) if manifest.exists() else {}
    def relative(key):
        return key if "/" in key or key in ("go.mod", "Makefile") else "graphql/service/subscription/" + key
    with tempfile.TemporaryDirectory(prefix=".nailink-prepare-", dir=root.parent) as temporary:
        stage = Path(temporary)
        staged = set(inputs) | {relative(key) for key in previous}
        for name in staged:
            source = root / name
            if source.is_file():
                destination = stage / name
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(source, destination)
        for directory in ("db", "dae-core/control"):
            (stage / directory).mkdir(parents=True, exist_ok=True)
        if manifest.exists():
            shutil.copy2(manifest, stage / manifest.name)
        _prepare_in_place(stage)
        generated = json.loads((stage / manifest.name).read_text())
        for key in generated:
            name = relative(key)
            destination = root / name
            if name not in staged and destination.exists() and destination.read_bytes() != (stage / name).read_bytes():
                raise ValueError("Unknown existing backend addition; refusing to overwrite: " + name)
        for key in generated:
            name = relative(key)
            destination = root / name
            destination.parent.mkdir(parents=True, exist_ok=True)
            os.replace(stage / name, destination)
        os.replace(stage / manifest.name, manifest)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("wing", type=Path)
    args = parser.parse_args()
    prepare(args.wing.resolve(strict=True))
    print("Router backend additions prepared; pinned submodule revisions unchanged")
