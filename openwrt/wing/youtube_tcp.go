// SPDX-License-Identifier: AGPL-3.0-only
package control

import (
	"errors"
	"strings"

	"github.com/daeuniverse/dae/component/outbound/dialer"
	outboundCommon "github.com/daeuniverse/outbound/common"
	proxyurl "github.com/daeuniverse/outbound/common/url"
	"github.com/daeuniverse/outbound/dialer/v2ray"
)

// Decline only the new QUIC flow, before dialing. The UDP pool's short,
// destination-scoped negative cache absorbs retransmissions. This is not a
// failed node and must never trigger reselection or mark a dialer unhealthy.
var errRouterPreferYouTubeTCP = errors.New("prefer TCP for YouTube on WebSocket")

func routerPreferYouTubeTCP(initial bool, port uint16, domain string, p *dialer.Property) bool {
	if !initial || port != 443 || domain == "" || p == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(domain, "."))
	for _, suffix := range []string{"googlevideo.com", "youtube.com", "youtube-nocookie.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return routerUsesWebSocket(p.Link)
		}
	}
	return false
}

// Check the selected node, never its display name or other group members.
// Shadowsocks plugins can carry UDP natively even when TCP uses WebSocket.
func routerUsesWebSocket(link string) bool {
	_, raw := outboundCommon.GetTagFromLinkLikePlaintext(link)
	if strings.Contains(raw, "->") {
		return false
	}
	scheme, _, ok := strings.Cut(raw, "://")
	if !ok {
		return false
	}
	switch scheme {
	case "vless", "trojan", "trojan-go":
		u, err := proxyurl.Parse(raw)
		return err == nil && strings.EqualFold(u.Query().Get("type"), "ws")
	case "vmess":
		v, err := v2ray.ParseVmessURL(raw)
		return err == nil && v != nil && strings.EqualFold(v.Net, "ws")
	}
	return false
}
