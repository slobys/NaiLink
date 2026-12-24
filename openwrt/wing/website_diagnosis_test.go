// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
	daeConfig "github.com/daeuniverse/dae/config"
)

func TestWebsiteConnectionMatchesOnlyTheProbe(t *testing.T) {
	payload := `{"uploadTotal":123,"connections":[
		{"metadata":{"sourceIP":"192.0.2.7","sourcePort":"42127","host":"chatgpt.com"},"chains":["other"]},
		{"metadata":{"sourceIP":"127.0.0.1","sourcePort":42128,"host":"chatgpt.com"},"chains":["another"]},
		{"metadata":{"sourceIP":"127.0.0.1","sourcePort":"42127","host":"gemini.google.com"},"chains":["wrong-domain"]},
		{"metadata":{"sourceIP":"127.0.0.1","sourcePort":42127,"host":"chatgpt.com"},"chains":["node:chosen","group:AI"]}
	]}`
	chain, err := websiteConnectionChain(strings.NewReader(payload), 42127, "chatgpt.com")
	if err != nil || !slices.Equal(chain, []string{"node:chosen", "group:AI"}) {
		t.Fatalf("unexpected route: %v (%v)", chain, err)
	}
	if payload, err := websiteConnectionChain(strings.NewReader(payload), 9999, "chatgpt.com"); err != nil || len(payload) != 0 {
		t.Fatal("matched an unrelated socket")
	}
}

func TestWebsiteOutletOnlyShowsKnownAppliedLabels(t *testing.T) {
	conf := &daeConfig.Config{
		Group: []daeConfig.Group{{Name: "AI"}},
		Node:  []daeConfig.KeyableString{"private-node:socks5://127.0.0.1:1080"},
	}
	group, node := websiteOutlet(conf, "mihomo", []string{routercore.MihomoName("group:AI"), routercore.MihomoName("node:private-node")})
	if group != "AI" || node != "private-node" {
		t.Fatalf("unexpected route %q %q", group, node)
	}
	if group, node := websiteOutlet(conf, "sing-box", []string{"socks5://private", "unknown"}); group != "" || node != "" {
		t.Fatal("returned a route absent from the applied configuration")
	}
	if result := routerDiagnoseWebsite(t.Context(), "https://127.0.0.1/"); result.Code != "invalid_target" {
		t.Fatal("accepted a URL in place of a known website")
	}
}

func TestWebsiteDiagnosisMeasuresWaitAfterRequest(t *testing.T) {
	const serverWait = 25 * time.Millisecond
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodHead {
			t.Error("expected a lightweight HEAD request")
		}
		time.Sleep(serverWait)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	observation := &websiteObservation{ms: make(map[string]int64)}
	ctx := httptrace.WithClientTrace(t.Context(), observation.trace(time.Now()))
	result := routerCheckConnectivityHTTP(ctx, server.Client(), server.URL)
	if result.HTTPStatus != http.StatusNoContent {
		t.Fatalf("unexpected result: %+v", result)
	}
	observation.mu.Lock()
	defer observation.mu.Unlock()
	wait, hasWait := observation.ms["responseWait"]
	tls, hasTLS := observation.ms["tls"]
	if !hasWait || !hasTLS || wait < serverWait.Milliseconds() || observation.ms["ttfb"] < wait+tls {
		t.Fatalf("unexpected HTTP timings: %v", observation.ms)
	}
}

func TestWebsiteDiagnosisReuse(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		pair, close, h2         bool
		first, second, requests int
		wantReuse               bool
	}{
		{"same socket", true, false, false, 204, 204, 2, true},
		{"http2", true, false, true, 204, 204, 2, true},
		{"no redial", true, true, false, 204, 204, 1, false},
		{"wrong second status", true, false, false, 204, 403, 2, false},
		{"no retry on error", true, false, false, 403, 204, 1, false},
		{"single HEAD", false, false, false, 204, 204, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, dials atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.pair && r.Method != http.MethodGet || !tc.pair && r.Method != http.MethodHead {
					t.Errorf("unexpected method %s", r.Method)
				}
				if tc.close {
					w.Header().Set("Connection", "close")
				}
				if requests.Add(1) == 1 {
					time.Sleep(20 * time.Millisecond)
					w.WriteHeader(tc.first)
				} else {
					w.WriteHeader(tc.second)
				}
			}))
			srv.EnableHTTP2 = tc.h2
			srv.StartTLS()
			defer srv.Close()
			tr := srv.Client().Transport.(*http.Transport).Clone()
			// The router's shared subscription transport disables keep-alives.
			tr.DisableKeepAlives = true
			defer tr.CloseIdleConnections()
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
			obs := &websiteObservation{ms: map[string]int64{}}
			got := measureWebsite(t.Context(), tr, obs, srv.URL, tc.pair)
			obs.mu.Lock()
			defer obs.mu.Unlock()
			_, reused := obs.ms["reuse"]
			if int(requests.Load()) != tc.requests || dials.Load() != 1 || got.HTTPStatus != tc.first ||
				reused != tc.wantReuse || obs.ms["ttfb"] < 20 {
				t.Fatalf("requests=%d, dials=%d, sample=%+v timings=%v", requests.Load(), dials.Load(), got, obs.ms)
			}
		})
	}
}

func TestWebsiteDiagnosisPublicTargets(t *testing.T) {
	for _, tc := range []struct{ key, host, path string }{
		{"chatgpt", "chatgpt.com", "/"},
		{"gemini", "gemini.google.com", "/"},
		{"google", "www.google.com", "/generate_204"},
		{"youtube", "www.youtube.com", "/generate_204"},
		{"github", "github.com", "/robots.txt"},
		{"https://127.0.0.1/", "", ""},
	} {
		if host, path := websiteDiagnosisTarget(tc.key); host != tc.host || path != tc.path {
			t.Errorf("unexpected target for %q: %q %q", tc.key, host, path)
		}
	}
}
