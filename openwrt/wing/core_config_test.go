// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
	daeConfig "github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"github.com/daeuniverse/dae/pkg/geodata"
	"google.golang.org/protobuf/proto"
)

func TestRouterCoreReportsEveryInvalidNodeInChinese(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	conf.Node = []daeConfig.KeyableString{
		"香港:vless://uuid@example.test:443?future_a=do-not-show&future_b=secret",
		"AI:trojan://secret@example.test:443?udp=invalid",
		"第三个:ssr://unsupported",
	}
	before := restartConfigKey(conf)
	_, _, err := singBoxConfig(conf, dirs, sbPorts{}, true)
	var issues sbNodeProblems
	if !errors.As(err, &issues) || len(issues) != 3 {
		t.Fatal("did not collect every node", err)
	}
	joined := strings.Join(issues, " ")
	for _, want := range []string{"香港", "AI", "第三个", "future_a、future_b", "UDP"} {
		if !strings.Contains(joined, want) {
			t.Fatal(joined)
		}
	}
	if strings.Contains(joined, "secret") || strings.Contains(joined, "do-not-show") || strings.Contains(joined, "unsupported_") || strings.Contains(joined, "://") {
		t.Fatal("unsafe/untranslated report", joined)
	}
	if before != restartConfigKey(conf) {
		t.Fatal("report changed source configuration")
	}
}

func TestRouterCoreWorkerProbeInterval(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, options string
		configured, want        time.Duration
	}{
		{"Worker address", "relay.demo.workers.dev", "", 30 * time.Second, 5 * time.Minute},
		{"Worker WebSocket host", "edge.example.test", "&host=relay.demo.workers.dev", 30 * time.Second, 5 * time.Minute},
		{"Worker longer interval", "relay.demo.workers.dev", "", 10 * time.Minute, 10 * time.Minute},
		{"ordinary node", "relay.example.test", "", 30 * time.Second, 30 * time.Second},
		{"lookalike host", "relay.demo.workers.dev.example.test", "", 30 * time.Second, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			conf.Group[0].CheckInterval = tc.configured
			conf.Node[0] = daeConfig.KeyableString("fixture:vless://00000000-0000-0000-0000-000000000001@" +
				tc.endpoint + ":443?type=ws&security=tls" + tc.options)
			before := restartConfigKey(conf)
			ports := sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Secret: "fixture"}
			profile, _, err := singBoxConfig(conf, dirs, ports, true)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, outbound := range mhObjects(profile["outbounds"]) {
				if outbound["tag"] == "group:proxy" {
					found = true
					if outbound["type"] != "urltest" || outbound["interval"] != tc.want.String() {
						t.Fatal("sing-box automatic group cadence", outbound)
					}
				}
			}
			if !found {
				t.Fatal("missing sing-box automatic group")
			}
			if tc.name == "Worker address" {
				if binary := os.Getenv("DAED_TEST_SINGBOX"); binary != "" {
					checkWorkerProfile(t, profile, binary, "check", "-c")
				}
			}
			profile, _, err = coreCanonicalConfig(conf, dirs, ports, true, "mihomo")
			if err != nil {
				t.Fatal(err)
			}
			profile, err = mihomoFromCanonical(profile, conf, ports)
			if err != nil {
				t.Fatal(err)
			}
			found = false
			for _, group := range mhObjects(profile["proxy-groups"]) {
				if group["type"] == "url-test" {
					found = true
					if group["interval"] != int(tc.want/time.Second) {
						t.Fatal("mihomo automatic group cadence", group)
					}
				}
			}
			if !found || restartConfigKey(conf) != before {
				t.Fatal("missing mihomo automatic group or source configuration changed")
			}
			if tc.name == "Worker address" {
				if binary := os.Getenv("DAED_TEST_MIHOMO"); binary != "" {
					delete(profile, "_nailink_dns")
					checkWorkerProfile(t, profile, binary, "-t", "-d", t.TempDir(), "-f")
				}
			}
		})
	}
}

func checkWorkerProfile(t *testing.T, profile sbObject, binary string, args ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.json")
	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, binary, append(args, path)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
}

func TestRouterCoreYouTubeGroupScope(t *testing.T) {
	ws := sbObject{"type": "ws"}
	outs := []sbObject{
		{"type": "vless", "tag": "a", "transport": ws},
		{"type": "vmess", "tag": "b", "transport": ws},
		{"type": "trojan", "tag": "c", "transport": ws},
		{"type": "hysteria2", "tag": "d"},
		{"type": "trojan", "tag": "chain", "transport": ws, "detour": "a"},
		{"type": "shadowsocks", "tag": "plugin", "transport": ws},
		{"type": "vless", "tag": "other", "transport": sbObject{"type": "grpc"}},
		{"type": "selector", "tag": "fixed", "outbounds": []string{"c"}},
		{"type": "urltest", "tag": "all", "outbounds": []string{"a", "b"}},
	}
	for _, m := range []string{"unknown", "d", "chain", "plugin", "other", "direct"} {
		outs = append(outs, sbObject{"type": "urltest", "tag": "mixed:" + m, "outbounds": []string{"a", m}})
	}
	if groups := nativeYouTubeTCPGroups(outs); !groups["all"] || !groups["fixed"] || len(groups) != 2 {
		t.Fatal(groups)
	}
	compiler := new(mhRuleCompiler)
	guard := nativeYouTubeReject(nil)
	guard["protocol"] = "quic"
	guard["domain_suffix"] = []string{"example.com"}
	if _, err := compiler.match(guard); err == nil {
		t.Fatal("unexpected widening of unrelated protocol match")
	}
}

func TestRouterCoreYouTubeNoWebSocketRoute(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	for _, tc := range []string{"socks", "direct"} {
		if tc == "direct" {
			conf.Node[0] = "fixture:vless://00000000-0000-0000-0000-000000000001@example.test:443?type=ws&security=tls"
			conf.Routing.Fallback = "direct"
		}
		profile, _, err := singBoxConfig(conf, dirs, sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Secret: "fixture"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if profile["dns"].(sbObject)["reverse_mapping"] != nil {
			t.Fatalf("%s: unrelated DNS behavior changed", tc)
		}
	}
}

func TestRouterCoreYouTubePreference(t *testing.T) {
	for _, engine := range []string{"sing-box", "mihomo"} {
		for _, dial := range []string{"domain", "ip"} {
			t.Run(engine+"/"+dial, func(t *testing.T) {
				conf, dirs := coreFixtureConfig(t)
				conf.Global.DialMode = dial
				conf.Node[0] = "fixture:vless://00000000-0000-0000-0000-000000000001@example.test:443?type=ws&security=tls"
				// A direct rule precedes an explicit proxy rule and a proxy fallback.
				conf.Routing.Rules[3].Outbound.Name = "proxy"
				key := restartConfigKey(conf)
				ports := sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Secret: "fixture"}
				for _, transparent := range []bool{false, true} {
					p, _, err := coreCanonicalConfig(conf, dirs, ports, transparent, engine)
					if err != nil {
						t.Fatal(err)
					}
					if key != restartConfigKey(conf) {
						t.Fatal("changed source configuration")
					}
					if enabled := p["dns"].(sbObject)["reverse_mapping"] == true; enabled != (transparent && engine == "sing-box") {
						t.Fatalf("unexpected DNS fallback for %s transparent=%t: %t", engine, transparent, enabled)
					}
					rules := mhObjects(p["route"].(sbObject)["rules"])
					if !transparent {
						for _, rule := range rules {
							if rule["action"] == "reject" {
								t.Fatal("changed probe routing")
							}
						}
						continue
					}
					if len(rules) < 8 || rules[0]["action"] != "sniff" || rules[1]["action"] != "hijack-dns" ||
						rules[4]["outbound"] != "direct" || rules[5]["action"] != "reject" || rules[6]["outbound"] != "group:proxy" ||
						rules[7]["action"] != "reject" {
						t.Fatal("wrong route priority", rules)
					}
					sub := mhObjects(rules[5]["rules"])
					if len(sub) != 2 || rules[5]["mode"] != "and" || sub[0]["rule_set"] == nil ||
						sub[0]["outbound"] != nil || sub[0]["action"] != nil || sub[0]["override_domain"] != nil {
						t.Fatal("explicit match must stay conditional", sub)
					}
					for _, test := range []sbObject{sub[1], rules[7]} {
						if strings.Join(mhStrings(test["domain_suffix"]), ",") != "youtube.com,googlevideo.com,youtube-nocookie.com" ||
							strings.Join(mhStrings(test["network"]), ",") != "udp" || strings.Join(mhStrings(test["port"]), ",") != "443" ||
							test["protocol"] != nil {
							t.Fatal("unexpected scope", test)
						}
					}
					if engine == "mihomo" {
						mh, err := mihomoFromCanonical(p, conf, ports)
						if err != nil {
							t.Fatal(err)
						}
						lines := mhStrings(mh["rules"])
						for _, i := range []int{3, 5} {
							if len(lines) <= i || !strings.HasSuffix(lines[i], ",REJECT") || !strings.Contains(lines[i], "NETWORK,UDP") ||
								!strings.Contains(lines[i], "DST-PORT,443") || !strings.Contains(lines[i], "DOMAIN-SUFFIX,googlevideo.com") {
								t.Fatal("wrong mihomo rule", lines)
							}
						}
					}
				}
			})
		}
	}
}

func TestRouterCorePreservesDomainDialAfterRouteSelection(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	for _, mode := range []string{"domain", "ip"} {
		conf.Global.DialMode = mode
		key := restartConfigKey(conf)
		profile, _, err := singBoxConfig(conf, dirs, sbPorts{}, true)
		if err != nil {
			t.Fatal(err)
		}
		sawProxy := false
		for _, rule := range profile["route"].(sbObject)["rules"].([]sbObject) {
			if outbound, ok := rule["outbound"].(string); ok {
				if outbound == "direct" && rule["override_domain"] != nil {
					t.Fatal("changed direct rule addressing")
				}
				if outbound != "direct" {
					sawProxy = true
					if (rule["override_domain"] == true) != (mode == "domain") {
						t.Fatal("lost explicit dial mode", mode)
					}
				}
			}
		}
		// IP mode may retain the native final route instead of adding a catch-all.
		if mode == "domain" && !sawProxy {
			t.Fatal("missing proxy domain dial route")
		}
		if key != restartConfigKey(conf) {
			t.Fatal("changed source configuration")
		}
	}
	conf.Global.DialMode = "domain++"
	if _, _, err := singBoxConfig(conf, dirs, sbPorts{}, true); err == nil || err.Error() != "unsupported_dial_mode" {
		t.Fatal("silently approximated advanced dial mode", err)
	}
}

func TestRouterCoreExternalGeodataPreservesRulesAndRevision(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	for _, kind := range []string{"geoip", "geosite"} {
		data, err := os.ReadFile(filepath.Join(dirs[0], kind+".dat"))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dirs[0], "adzero-"+kind+".dat"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := &sbConverter{conf: conf, dirs: dirs, geo: map[string]string{}}
	before := restartConfigKey(conf)
	for _, f := range []*config_parser.Function{
		{Name: "domain", Params: []*config_parser.Param{{Key: "ext", Val: "adzero-geosite.dat:cn"}}},
		{Name: "dip", Params: []*config_parser.Param{{Key: "ext", Val: "adzero-geoip.dat:cn"}}},
	} {
		if _, err := c.function(f, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.rulesets) != 2 || before != restartConfigKey(conf) {
		t.Fatal("external rules changed source or were dropped")
	}
	for _, bad := range []string{"../geosite.dat:cn", "/etc/geosite.dat:cn", "invalid", "file.json:cn"} {
		if _, err := c.function(&config_parser.Function{Name: "domain", Params: []*config_parser.Param{{Key: "ext", Val: bad}}}, false); err == nil {
			t.Fatal("accepted unsafe external reference", bad)
		}
	}
	old := routercore.Fingerprint(routerCurrentGeodataIdentity(dirs))
	if err := os.WriteFile(filepath.Join(dirs[0], "adzero-geosite.dat"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if old == routercore.Fingerprint(routerCurrentGeodataIdentity(dirs)) {
		t.Fatal("external rule updates did not invalidate plan")
	}
}

func TestRouterCoreNativeCheckTimeoutIsNotConfigurationFailure(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "check-fixture")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 'sing-box version "+routercore.SingBoxVersion+"'; exit 0; fi\nexec sleep 5\n"), 0700); err != nil {
		t.Fatal(err)
	}
	oldBinary, oldDir := routerSingBoxBinary, routerCoreRuntimeDir
	routerSingBoxBinary = binary
	routerCoreRuntimeDir = filepath.Join(root, "private")
	defer func() { routerSingBoxBinary = oldBinary; routerCoreRuntimeDir = oldDir }()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := routerCheckSingBoxProfile(ctx, sbObject{}); err == nil || err.Error() != "core_configuration_check_timeout" {
		t.Fatal(err)
	}
}

func coreFixtureConfig(t *testing.T) (*daeConfig.Config, []string) {
	t.Helper()
	root := t.TempDir()
	ipdata := &geodata.GeoIPList{Entry: []*geodata.GeoIP{{CountryCode: "private", Cidr: []*geodata.CIDR{{Ip: []byte{10, 0, 0, 0}, Prefix: 8}}}, {CountryCode: "cn", Cidr: []*geodata.CIDR{{Ip: []byte{1, 2, 3, 0}, Prefix: 24}}}}}
	domains := &geodata.GeoSiteList{Entry: []*geodata.GeoSite{{CountryCode: "cn", Domain: []*geodata.Domain{{Type: geodata.Domain_RootDomain, Value: "cn"}}}}}
	for name, value := range map[string]proto.Message{"geoip.dat": ipdata, "geosite.dat": domains} {
		data, err := proto.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	text := `global { lan_interface: lan0
 wan_interface: auto
 check_interval: 30s
 tcp_check_url: 'http://cp.cloudflare.com'
 }
 node { fixture: 'socks5://127.0.0.1:1080' }
 group { proxy { filter: name(fixture)
 policy: min_moving_avg
 } }
 dns { upstream { alidns: 'udp://223.5.5.5:53'
 googledns: 'tcp+udp://8.8.8.8:53'
 }
 routing { request { qname(geosite:cn) -> alidns
 fallback: googledns
 } } }
 routing { pname(NetworkManager, systemd-resolved, dnsmasq) -> must_direct
 dip(geoip:private) -> direct
 dip(geoip:cn) -> direct
 domain(geosite:cn) -> direct
 fallback: proxy
 }`
	sections, err := config_parser.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := daeConfig.New(sections)
	if err != nil {
		t.Fatal(err)
	}
	return conf, []string{root}
}
func TestRouterCoreDefaultConfigurationConversion(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	original := restartConfigKey(conf)
	profile, warnings, err := singBoxConfig(conf, dirs, sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Secret: "fixture"}, true)
	if err != nil {
		for _, rule := range conf.Routing.Rules {
			t.Logf("outbound: %#v", rule.Outbound)
		}
		t.Fatal(err)
	}
	if len(warnings) < 2 {
		t.Fatal("lost semantic differences")
	}
	if len(profile["inbounds"].([]sbObject)) != 3 {
		t.Fatal("missing TUN or private management listeners")
	}
	if original != restartConfigKey(conf) {
		t.Fatal("changed source config")
	}
	binary := os.Getenv("DAED_TEST_SINGBOX")
	if binary == "" {
		t.Skip("set DAED_TEST_SINGBOX for real native configuration validation")
	}
	oldBinary, oldRuntime := routerSingBoxBinary, routerCoreRuntimeDir
	routerSingBoxBinary = binary
	routerCoreRuntimeDir = t.TempDir()
	if err := os.Chmod(routerCoreRuntimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { routerSingBoxBinary = oldBinary; routerCoreRuntimeDir = oldRuntime })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err = routerCheckSingBox(ctx, conf, dirs, true); err != nil {
		path := filepath.Join(t.TempDir(), "config.json")
		data, _ := json.Marshal(profile)
		_ = os.WriteFile(path, data, 0600)
		output, _ := exec.CommandContext(ctx, binary, "check", "--disable-color", "-c", path).CombinedOutput()
		t.Fatalf("%v: %s", err, output)
	}
}

func TestRouterCoreExplicitNodeBootstrapPreservesWebsiteDNS(t *testing.T) {
	for _, address := range []string{"1.1.1.1:5353", "[2606:4700:4700::1111]:53"} {
		t.Run(address, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			baseline, _, err := singBoxConfig(conf, dirs, sbPorts{}, true)
			if err != nil {
				t.Fatal(err)
			}
			before := baseline["dns"].(sbObject)
			conf.Global.BootstrapResolver = address
			original := restartConfigKey(conf)
			profile, _, err := singBoxConfig(conf, dirs, sbPorts{}, true)
			if err != nil {
				t.Fatal(err)
			}
			dns := profile["dns"].(sbObject)
			servers := dns["servers"].([]sbObject)
			previous := before["servers"].([]sbObject)
			if len(servers) != len(previous)+1 || dns["final"] != before["final"] {
				t.Fatal("node bootstrap replaced website DNS")
			}
			oldServers, _ := json.Marshal(previous)
			newServers, _ := json.Marshal(servers[:len(previous)])
			oldRules, _ := json.Marshal(before["rules"])
			newRules, _ := json.Marshal(dns["rules"])
			if string(oldServers) != string(newServers) || string(oldRules) != string(newRules) {
				t.Fatal("changed website DNS upstreams or routing")
			}
			server := servers[len(previous)]
			if server["tag"] != "dns:nailink-bootstrap" || server["type"] != "udp" || server["detour"] != nil {
				t.Fatal("node resolver inherited the website proxy detour")
			}
			route := profile["route"].(sbObject)
			if route["default_domain_resolver"].(sbObject)["server"] != server["tag"] {
				t.Fatal("sing-box did not select the explicit node resolver")
			}
			mh, err := mihomoFromCanonical(profile, conf, sbPorts{})
			if err != nil {
				t.Fatal(err)
			}
			canonical := mh["_nailink_dns"].(sbObject)
			if canonical["route"].(sbObject)["default_domain_resolver"].(sbObject)["server"] != server["tag"] {
				t.Fatal("mihomo DNS bridge lost the explicit node resolver")
			}
			if restartConfigKey(conf) != original {
				t.Fatal("modified the user's source configuration")
			}
		})
	}
}

func TestRouterCoreRejectsInvalidExplicitBootstrap(t *testing.T) {
	for _, address := range []string{"resolver.example:53", "https://1.1.1.1/dns-query", "1.1.1.1:0", "2606:4700:4700::1111:53"} {
		conf, dirs := coreFixtureConfig(t)
		conf.Global.BootstrapResolver = address
		if _, _, err := singBoxConfig(conf, dirs, sbPorts{}, true); err == nil {
			t.Fatal("silently ignored invalid bootstrap", address)
		}
	}
}

func TestRouterCoreNodeBootstrapDoesNotCollideWithUserDNSTags(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	conf.Global.BootstrapResolver = "1.1.1.1:53"
	conf.Dns.Upstream = append(conf.Dns.Upstream, daeConfig.KeyableString("nailink-bootstrap:udp://9.9.9.9:53"))
	profile, _, err := singBoxConfig(conf, dirs, sbPorts{}, true)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, server := range profile["dns"].(sbObject)["servers"].([]sbObject) {
		tag := server["tag"].(string)
		if tags[tag] {
			t.Fatal("duplicate DNS server tag", tag)
		}
		tags[tag] = true
	}
	if profile["route"].(sbObject)["default_domain_resolver"].(sbObject)["server"] == "dns:nailink-bootstrap" {
		t.Fatal("node resolver selected the user's website DNS alias")
	}
}

func TestRouterCoreServiceIPv6AssetsRequireEveryCategory(t *testing.T) {
	_, dirs := coreFixtureConfig(t)
	if RouterServiceIPv6AssetsAvailable(dirs) {
		t.Fatal("CN-only rules accepted for automatic upgrade")
	}
	data := &geodata.GeoSiteList{}
	for _, code := range []string{"GOOGLE", "YOUTUBE", "GITHUB"} {
		data.Entry = append(data.Entry, &geodata.GeoSite{CountryCode: code, Domain: []*geodata.Domain{{Type: geodata.Domain_RootDomain, Value: "fixture.example"}}})
	}
	encoded, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dirs[0], "geosite.dat")
	if err = os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if !RouterServiceIPv6AssetsAvailable(dirs) {
		t.Fatal("complete service rule data rejected")
	}
	if err = os.WriteFile(path, []byte("invalid geodata"), 0600); err != nil {
		t.Fatal(err)
	}
	if RouterServiceIPv6AssetsAvailable(dirs) {
		t.Fatal("corrupt geodata accepted")
	}
}
func TestRouterCoreUnsupportedConfigNeverFallsBackToDirect(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	conf.Global.Mptcp = true
	if _, _, err := singBoxConfig(conf, dirs, sbPorts{}, true); err == nil {
		t.Fatal("silently ignored MPTCP")
	}
	conf.Global.Mptcp = false
	conf.Routing.Rules = append(conf.Routing.Rules, &config_parser.RoutingRule{AndFunctions: []*config_parser.Function{{Name: "mac", Params: []*config_parser.Param{{Val: "00:11:22:33:44:55"}}}}, Outbound: config_parser.Function{Name: "direct"}})
	if _, _, err := singBoxConfig(conf, dirs, sbPorts{}, true); err == nil {
		t.Fatal("silently ignored routing constraint")
	}
}
