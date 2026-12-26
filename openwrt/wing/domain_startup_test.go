// SPDX-License-Identifier: AGPL-3.0-only
package domain_matcher

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/daeuniverse/dae/common/consts"
	"github.com/sirupsen/logrus"
)

func TestRouterStartupDomainSets(t *testing.T) {
	// A single long branch wraps a queue many times. Wide levels, duplicate
	// keys and prefix keys exercise the same node indexes.
	for _, n := range []int{1, 2, 31, 64, 173, 1024} {
		trie := NewAhocorasickSlimtrie(logrus.StandardLogger(), 32)
		ref := NewBruteforce(32)
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("%d.%s.example", i, strings.Repeat("abc", i%17+1))
		}
		for _, m := range []interface {
			AddSet(int, []string, consts.RoutingDomainKey)
			Build() error
		}{ref, trie} {
			m.AddSet(0, keys, consts.RoutingDomainKey_Full)
			m.AddSet(1, append(keys, keys[0], "abc.example", ".sub.example"), consts.RoutingDomainKey_Suffix)
			if err := m.Build(); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range append(keys, "sub.example", "abc.example", "other.example") {
			for _, host := range []string{key, "x." + key, "x" + key, key + ".invalid"} {
				got, want := trie.MatchDomainBitmap(host), ref.MatchDomainBitmap(host)
				if !slices.Equal(got, want) {
					t.Fatalf("%s: got %v, want %v", host, got, want)
				}
			}
		}
	}
}

func BenchmarkRouterColdDomainBuild(b *testing.B) {
	keys := make([]string, 50000)
	for i := range keys {
		keys[i] = fmt.Sprintf("domain-%d.example-%d.test", i, i%257)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m := NewAhocorasickSlimtrie(logrus.StandardLogger(), 32)
		m.AddSet(0, keys, consts.RoutingDomainKey_Suffix)
		if err := m.Build(); err != nil {
			b.Fatal(err)
		}
	}
}
