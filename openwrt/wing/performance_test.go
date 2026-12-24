// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"bytes"
	"context"
	"fmt"
	"github.com/daeuniverse/dae-wing/routercore"
	daeConfig "github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/pkg/config_parser"
	dnsmessage "github.com/miekg/dns"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type nodeDNSRoundTripper func(*http.Request) (*http.Response, error)

func TestRouterCoreNativeNodeDNSKeepsExplicitBootstrap(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		conf, _ := coreFixtureConfig(t)
		conf.Global.NailinkNodeDNS = routercore.PackNodeDNS(`{"node.fixture.test":["https://dns.google/dns-query"]}`)
		want := "223.5.5.5"
		if explicit {
			conf.Global.BootstrapResolver = "1.1.1.1:53"
			want = "1.1.1.1"
		}
		before := restartConfigKey(conf)
		_, bridge, err := routerWithNodeDNS(conf, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if bridge.upstreams["fallback"]["server"] != want {
			bridge.Close()
			t.Fatal("native subscription DNS bridge ignored the bootstrap choice")
		}
		bridge.Close()
		if restartConfigKey(conf) != before {
			t.Fatal("changed the saved bootstrap choice")
		}
	}
}

func TestNodeDNSMetadataSurvivesRecoverySnapshot(t *testing.T) {
	conf, _ := coreFixtureConfig(t)
	conf.Global.NailinkNodeDNS = routercore.PackNodeDNS(`{"node.fixture.test":["https://dns.google/dns-query?value=a'b"]}`)
	encoded, err := conf.Marshal(2)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := config_parser.Parse(string(encoded))
	if err != nil {
		t.Fatal("snapshot parse failed", err)
	}
	restored, err := daeConfig.New(sections)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Global.NailinkNodeDNS != conf.Global.NailinkNodeDNS {
		t.Fatal("recovery lost node DNS metadata")
	}
}

func (f nodeDNSRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNodeDNSBridgeForwardsOnlyExactServerHostPolicy(t *testing.T) {
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fallback := &dnsmessage.Server{PacketConn: packet, Handler: dnsmessage.HandlerFunc(func(w dnsmessage.ResponseWriter, q *dnsmessage.Msg) {
		a := new(dnsmessage.Msg)
		a.SetReply(q)
		if q.Question[0].Qtype == dnsmessage.TypeA {
			a.Answer = append(a.Answer, &dnsmessage.A{Hdr: dnsmessage.RR_Header{Name: q.Question[0].Name, Rrtype: dnsmessage.TypeA, Class: dnsmessage.ClassINET, Ttl: 60}, A: net.ParseIP("192.0.2.10")})
		}
		_ = w.WriteMsg(a)
	})}
	go fallback.ActivateAndServe()
	defer fallback.Shutdown()
	conf := &daeConfig.Config{Global: daeConfig.Global{BootstrapResolver: packet.LocalAddr().String(), NailinkNodeDNS: `{"node.fixture.test":["https://dns.google/dns-query"]}`}}
	effective, bridge, err := routerWithNodeDNS(conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	var doh atomic.Int32
	bridge.httpMu.Lock()
	bridge.httpClients = map[int]*http.Client{0: {Transport: nodeDNSRoundTripper(func(r *http.Request) (*http.Response, error) {
		doh.Add(1)
		raw, _ := io.ReadAll(r.Body)
		q := new(dnsmessage.Msg)
		if err := q.Unpack(raw); err != nil {
			return nil, err
		}
		a := new(dnsmessage.Msg)
		a.SetReply(q)
		a.Answer = append(a.Answer, &dnsmessage.A{Hdr: dnsmessage.RR_Header{Name: q.Question[0].Name, Rrtype: dnsmessage.TypeA, Class: dnsmessage.ClassINET, Ttl: 60}, A: net.ParseIP("192.0.2.20")})
		wire, _ := a.Pack()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/dns-message"}}, Body: io.NopCloser(bytes.NewReader(wire))}, nil
	})}}
	bridge.httpMu.Unlock()
	for name, want := range map[string]string{"node.fixture.test.": "192.0.2.20", "website.fixture.test.": "192.0.2.10"} {
		q := new(dnsmessage.Msg)
		q.SetQuestion(name, dnsmessage.TypeA)
		a, _, err := (&dnsmessage.Client{Timeout: time.Second}).Exchange(q, effective.Global.BootstrapResolver)
		if err != nil || len(a.Answer) != 1 || a.Answer[0].(*dnsmessage.A).A.String() != want {
			t.Fatal(fmt.Sprint("wrong resolver for ", name), err)
		}
	}
	if doh.Load() != 1 {
		t.Fatal("website query leaked into node DNS policy", doh.Load())
	}
}

func TestNodeDNSBridgeLifecycleAndImmutableConfig(t *testing.T) {
	conf := &daeConfig.Config{Global: daeConfig.Global{NailinkNodeDNS: `{"node.fixture.test":["https://dns.google/dns-query"]}`}}
	effective, bridge, err := routerWithNodeDNS(conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	if conf.Global.BootstrapResolver != "" || len(conf.Dns.Upstream) != 0 {
		t.Fatal("original configuration mutated")
	}
	if effective.Global.BootstrapResolver == "" || len(effective.Dns.Routing.Request.Rules) != 1 {
		t.Fatal("runtime node routing missing")
	}
	bridge.Close()
	bridge.Close()
	if _, err = net.DialTimeout("tcp", effective.Global.BootstrapResolver, 50*time.Millisecond); err == nil {
		t.Fatal("resolver listener survived close")
	}
	_, err = bridge.nodeDNSDialer(&net.Dialer{}).DialContext(context.Background(), "tcp", "127.0.0.1:443")
	if err == nil {
		t.Fatal("private resolver dial was not blocked")
	}
}

func TestNativeProbeSeparatesColdAndVerifiedReuse(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(204) }))
	defer srv.Close()
	dial := routerProbeDialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
		time.Sleep(80 * time.Millisecond)
		return (&net.Dialer{}).DialContext(ctx, network, address)
	})
	r := routerProbeHTTPTimeout(context.Background(), dial, daeConfig.Global{TcpCheckUrl: []string{srv.URL + "/generate_204"}}, time.Second)
	if !r.Alive || r.Latency < 75 || r.SteadyMs == nil || *r.SteadyMs >= r.Latency || requests.Load() != 2 {
		t.Fatal("cold/reused measurements", r, requests.Load())
	}
}

func TestProbeChoosesFirstResponseBeforeWaitingForReuse(t *testing.T) {
    slowStarted := make(chan struct{})
    firstWarm := make(chan struct{})
    loserCanceled := make(chan struct{})
    var fastRequests, slowRequests atomic.Int32
    const warmDelay = 105 * time.Millisecond
    first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if fastRequests.Add(1) == 1 {
            select {
            case <-slowStarted:
            case <-r.Context().Done():
                return
            }
        } else {
            close(firstWarm)
            time.Sleep(warmDelay)
        }
        w.WriteHeader(http.StatusNoContent)
    }))
    defer first.Close()
    second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if slowRequests.Add(1) == 1 {
            close(slowStarted)
            select {
            case <-firstWarm:
                select {
                case <-r.Context().Done():
                    close(loserCanceled)
                    return
                case <-time.After(20 * time.Millisecond):
                }
            case <-r.Context().Done():
                close(loserCanceled)
                return
            }
        }
        w.WriteHeader(http.StatusNoContent)
    }))
    defer second.Close()

    dial := routerProbeDialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
        host, _, err := net.SplitHostPort(address)
        if err != nil {
            return nil, err
        }
        listener := first.Listener
        if host == "2001:db8::1" {
            listener = second.Listener
        }
        return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
    })
    result := routerProbeHTTPTimeout(context.Background(), dial, daeConfig.Global{
        TcpCheckUrl: []string{"http://probe.test/generate_204", "192.0.2.1", "2001:db8::1"},
        TcpCheckHttpMethod: http.MethodHead,
    }, time.Second)
    if !result.Alive || result.SteadyMs == nil || *result.SteadyMs < int32(warmDelay.Milliseconds()) {
        t.Fatalf("result did not use the first successful connection: %+v", result)
    }
    select {
    case <-loserCanceled:
    case <-time.After(time.Second):
        t.Fatal("slower address was left running")
    }
    if fastRequests.Load() != 2 || slowRequests.Load() != 1 {
        t.Fatalf("unexpected requests: winning=%d losing=%d", fastRequests.Load(), slowRequests.Load())
    }
}

func TestNativeProbeDoesNotInventReuseForClosingServer(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Connection", "close")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	r := routerProbeHTTPTimeout(context.Background(), routerProbeDialFunc((&net.Dialer{}).DialContext), daeConfig.Global{TcpCheckUrl: []string{srv.URL + "/generate_204"}}, time.Second)
	if !r.Alive || r.SteadyMs != nil || requests.Load() != 1 {
		t.Fatal("invented reused latency", r)
	}
}

func TestSharedHTTPProbeRejectsUntrustedCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	r := ProbeRouterHTTP(context.Background(), routerProbeDialFunc((&net.Dialer{}).DialContext), daeConfig.Global{TcpCheckUrl: []string{srv.URL + "/generate_204"}})
	if r.Alive || r.Message != "tls_failed" || r.SteadyMs != nil {
		t.Fatal("untrusted certificate classification or acceptance", r)
	}
}
