// SPDX-License-Identifier: AGPL-3.0-only
package node

import (
	"context"
	"encoding/json"
	"github.com/daeuniverse/dae-wing/common"
	"github.com/daeuniverse/dae-wing/db"
	"github.com/graph-gophers/graphql-go"
	"strings"
	"testing"
	"time"
)

func TestServiceCacheScopeProfileAndNodeIsolation(t *testing.T) {
	ids := jobFixture(t)
	ctx := context.Background()
	scope, err := serviceScope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var n db.Node
	db.DB(ctx).First(&n, 1)
	message := "service_accessible"
	r := &LatencyResolver{NodeID: n.ID, NodeFingerprintV: latencyNodeFingerprint(&n), TestedAtV: time.Now(), AliveVal: true, MessageV: &message}
	if !storeServiceResult(ctx, "dae", "ai", scope, r) {
		t.Fatal("could not cache result")
	}
	if _, ok := cachedServiceResult("dae", "ai", scope, &n, false); !ok {
		t.Fatal("lost result")
	}
	for _, p := range []struct{ core, profile string }{{"sing-box", "ai"}, {"dae", "netflix"}} {
		if _, ok := cachedServiceResult(p.core, p.profile, scope, &n, false); ok {
			t.Fatal("cross-profile or core cache")
		}
	}
	n.Link += "changed"
	if _, ok := cachedServiceResult("dae", "ai", scope, &n, false); ok {
		t.Fatal("stale node reused")
	}
	if storeServiceResult(ctx, "dae", "ai", scope, &LatencyResolver{NodeID: n.ID, NodeFingerprintV: latencyNodeFingerprint(&n)}) {
		t.Fatal("changed-node result committed")
	}
	db.DB(ctx).Model(&db.Config{}).Where("selected = ?", true).Update("global", "global {log_level: warn}")
	changed, e := serviceScope(ctx)
	if e != nil || changed == scope {
		t.Fatal("DNS/global scope not invalidated", e)
	}
	if _, ok := cachedServiceResult("dae", "ai", changed, &n, false); ok {
		t.Fatal("old DNS reused")
	}
	if _, e = ServiceResults(ctx, []graphql.ID{}, "ai"); e != nil {
		t.Fatal(e)
	}
	_ = ids
}
func TestServiceJobCachedCompletionAndNoLatencyPollution(t *testing.T) {
	ids := jobFixture(t)
	ctx := context.Background()
	scope, _ := serviceScope(ctx)
	// jobFixture deliberately uses the same link for four different rows.
	want := map[graphql.ID]bool{}
	for i, id := range ids {
		decoded, _ := common.DecodeCursor(id)
		var n db.Node
		db.DB(ctx).First(&n, decoded)
		want[id] = i%2 == 0
		if !storeServiceResult(ctx, "dae", "proxy", scope, &LatencyResolver{NodeID: n.ID, NodeFingerprintV: latencyNodeFingerprint(&n), TestedAtV: time.Now(), AliveVal: want[id]}) {
			t.Fatal("could not seed result")
		}
	}
	check := func(rows []testJobResult) {
		t.Helper()
		seen := map[graphql.ID]bool{}
		for _, r := range rows {
			if alive, ok := want[r.ID]; !ok || seen[r.ID] || r.Alive != alive || r.Source != "service" {
				t.Fatalf("wrong or repeated service result for %s", r.ID)
			}
			seen[r.ID] = true
		}
		if len(seen) != len(want) {
			t.Fatalf("got %d distinct IDs, want %d", len(seen), len(want))
		}
	}
	saved, err := ServiceResults(ctx, ids, "proxy")
	var rows []testJobResult
	if err != nil || json.Unmarshal([]byte(saved), &rows) != nil {
		t.Fatal("reading cache failed", err)
	}
	check(rows)
	raw, err := StartServiceJob(ctx, ids, strings.Repeat("s", 32), "proxy", false)
	if err != nil {
		t.Fatal(err)
	}
	var first testJobStatus
	if err = json.Unmarshal([]byte(raw), &first); err != nil {
		t.Fatal(err)
	}
	s := waitJob(t, first.ID)
	if s.Phase != "completed" || s.Completed != len(ids) || s.Profile != "proxy" {
		t.Fatal("cached job failed", s.Phase, s.Completed)
	}
	if _, err = StartLatencyJob(ctx, ids, strings.Repeat("s", 32)); err == nil {
		t.Fatal("latency reused service operation")
	}
	check(s.Results)
	var firstNode db.Node
	decoded, _ := common.DecodeCursor(ids[0])
	if err := db.DB(ctx).First(&firstNode, decoded).Error; err != nil {
		t.Fatal(err)
	}
	if _, ok := cachedServiceResult("dae", "proxy", scope, &firstNode, true); ok {
		t.Fatal("force refresh used the cache")
	}
	delete(want, ids[0])
	saved, err = ServiceResults(ctx, ids, "proxy")
	if err != nil || json.Unmarshal([]byte(saved), &rows) != nil {
		t.Fatal("reading cache after refresh failed", err)
	}
	check(rows)
	if _, err = CancelServiceJob(strings.Repeat("x", 32)); err != nil {
		t.Fatal("unknown cancellation not idempotent")
	}
}

func TestServiceCacheOutOfOrderExpiryAndCapacity(t *testing.T) {
	c := serviceResultCache{values: make(map[serviceCacheKey]testJobResult)}
	now := time.Now()
	fresh := testJobResult{Tested: now}
	for id := uint(1); id <= serviceCacheLimit; id++ {
		c.put(serviceCacheKey{NodeID: id}, fresh, now)
	}
	// An earlier probe may finish later. Updating this node at capacity
	// must not evict an unrelated result.
	first := serviceCacheKey{NodeID: 1}
	c.put(first, testJobResult{Tested: now.Add(-serviceCacheTTL + time.Second)}, now)
	if len(c.values) != serviceCacheLimit || !c.nextExpiry.Equal(now.Add(time.Second)) {
		t.Fatal("replacement changed capacity or missed earlier expiry")
	}
	c.put(serviceCacheKey{NodeID: serviceCacheLimit + 1}, fresh, now.Add(2*time.Second))
	if _, ok := c.values[first]; ok || len(c.values) != serviceCacheLimit {
		t.Fatal("expired result was not reclaimed before eviction")
	}
	c.put(serviceCacheKey{NodeID: serviceCacheLimit + 2}, fresh, now.Add(3*time.Second))
	if len(c.values) != serviceCacheLimit {
		t.Fatal("cache exceeded its bound")
	}
}
