// SPDX-License-Identifier: AGPL-3.0-only
package control

import (
	"encoding/base64"
	"testing"

	"github.com/daeuniverse/dae/component/outbound/dialer"
)

func TestRouterYouTubeTCP(t *testing.T) {
	const ws = "vless://id@example.org:443?security=tls&type=ws"
	const host = "rr3---sn-test.googlevideo.com"
	vmess := "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"v":"2","add":"example.org","port":"443","net":"ws"}`))
	for _, tt := range []struct {
		name, host, link string
		port             uint16
		initial, want    bool
	}{
		{"vless", host, ws, 443, true, true},
		{"tagged", "WWW.YouTube.Com.", "tag:" + ws, 443, true, true},
		{"trojan", "youtube-nocookie.com", "trojan://pass@example.org:443?type=ws", 443, true, true},
		{"vmess", "googlevideo.com", vmess, 443, true, true},
		{"not initial", host, ws, 443, false, false},
		{"other port", host, ws, 8443, true, false},
		{"empty name", "", ws, 443, true, false},
		{"bad suffix", "notgooglevideo.com", ws, 443, true, false},
		{"bad prefix", "youtube.com.test", ws, 443, true, false},
		{"other Google", "accounts.google.com", ws, 443, true, false},
		{"native UDP", host, "hysteria2://pass@example.org:443?type=ws", 443, true, false},
		{"direct", host, "", 443, true, false},
		{"tcp", host, "vless://id@example.org:443?type=tcp#type=ws", 443, true, false},
		{"grpc", host, "trojan://pass@example.org:443?type=grpc", 443, true, false},
		{"chain", host, ws + "->" + ws, 443, true, false},
		{"bad vmess", host, "vmess://!", 443, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var p dialer.Property
			p.Link = tt.link
			if got := routerPreferYouTubeTCP(tt.initial, tt.port, tt.host, &p); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
	if routerPreferYouTubeTCP(true, 443, host, nil) {
		t.Fatal("unidentified node")
	}
}
