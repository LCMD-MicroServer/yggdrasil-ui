package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseNodeInfo(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want nodeInfo
	}{
		{"instance", `{"name":"box-a","peer":"tls://[fc03::1]:12345","yggdrasil-ui":true,"jumper":true}`,
			nodeInfo{IsInstance: true, Name: "box-a", PeerURI: "tls://[fc03::1]:12345", Jumper: true}},
		{"instance with version string", `{"yggdrasil-ui":"0.2.7"}`, nodeInfo{IsInstance: true}},
		{"not an instance", `{"buildname":"yggdrasil-develop","buildversion":"0.5.14"}`, nodeInfo{}},
		{"empty object", `{}`, nodeInfo{}},
		{"malformed", `not json`, nodeInfo{}},
		{"marker false", `{"yggdrasil-ui":false}`, nodeInfo{}},
		{"jumper only", `{"jumper":true}`, nodeInfo{Jumper: true}},
	}
	for _, tc := range cases {
		if got := parseNodeInfo([]byte(tc.raw)); got != tc.want {
			t.Fatalf("%s: parseNodeInfo = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestNormalizeDiscoverySettings(t *testing.T) {
	got, err := normalizeDiscoverySettings(DiscoverySettings{})
	if err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	if got.IntervalMinutes != discoveryDefaultInterval || got.MaxNodesPerRun != discoveryDefaultMaxNodes {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	if _, err := normalizeDiscoverySettings(DiscoverySettings{IntervalMinutes: 0, MaxNodesPerRun: -1}); err == nil {
		t.Fatalf("negative max nodes must be rejected")
	}
	big, err := normalizeDiscoverySettings(DiscoverySettings{MaxNodesPerRun: 9999})
	if err != nil || big.MaxNodesPerRun != discoveryMaxNodesLimit {
		t.Fatalf("max nodes should be capped: %+v err=%v", big, err)
	}
}

func TestAutoPeerURIsSkipsConfiguredAndCaps(t *testing.T) {
	d := NewDiscovery(defaultDiscoverySettings())
	for i, key := range []string{"k1", "k2", "k3", "k4", "k5"} {
		d.recordFrom(key, "addr"+key, "tree", nodeInfo{
			IsInstance: true,
			PeerURI:    "tls://peer" + string(rune('1'+i)) + ":12345",
		})
	}
	current := []string{"tls://peer1:12345"}
	got := d.autoPeerURIs(current)
	if len(got) != discoveryMaxNewPeers {
		t.Fatalf("expected %d candidates, got %d (%v)", discoveryMaxNewPeers, len(got), got)
	}
	for _, uri := range got {
		if uri == "tls://peer1:12345" {
			t.Fatalf("already configured peer must be skipped: %v", got)
		}
	}
	// Instances without an advertised peer cannot be auto-connected.
	d2 := NewDiscovery(defaultDiscoverySettings())
	d2.recordFrom("k", "addr", "tree", nodeInfo{IsInstance: true})
	if got := d2.autoPeerURIs(nil); len(got) != 0 {
		t.Fatalf("expected no candidates, got %v", got)
	}
}

func TestDiscoverySnapshotOrderAndConnectedFlag(t *testing.T) {
	d := NewDiscovery(defaultDiscoverySettings())
	d.recordFrom("b", "addrB", "tree", nodeInfo{IsInstance: true, Name: "beta", PeerURI: "tls://b:1"})
	d.recordFrom("a", "addrA", "tree", nodeInfo{IsInstance: true, Name: "alpha", PeerURI: "tls://a:1"})
	d.markConnected(map[string]bool{"tls://b:1": true})

	list, _, _, _, _ := d.Snapshot()
	if len(list) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(list))
	}
	if list[0].Name != "beta" || !list[0].Connected {
		t.Fatalf("connected instance should sort first: %+v", list[0])
	}
	if list[1].Name != "alpha" || list[1].Connected {
		t.Fatalf("unexpected second instance: %+v", list[1])
	}
	if list[0].FirstSeen.IsZero() || list[0].SeenAt.IsZero() {
		t.Fatalf("timestamps must be set: %+v", list[0])
	}
}

func TestDiscoveryForgetsStaleInstances(t *testing.T) {
	d := NewDiscovery(defaultDiscoverySettings())
	d.recordFrom("old", "addrOld", "tree", nodeInfo{IsInstance: true, Name: "old"})
	d.recordFrom("new", "addrNew", "tree", nodeInfo{IsInstance: true, Name: "new"})

	d.mu.Lock()
	stale := d.instances["old"]
	stale.SeenAt = time.Now().Add(-discoveryInstanceTTL - time.Hour)
	d.instances["old"] = stale
	d.mu.Unlock()

	d.finish(nil, 7, "selfAddr")
	list, _, lastErr, treeSize, selfAddr := d.Snapshot()
	if len(list) != 1 || list[0].Name != "new" {
		t.Fatalf("stale instance should be dropped: %+v", list)
	}
	if lastErr != "" || treeSize != 7 || selfAddr != "selfAddr" {
		t.Fatalf("unexpected state: err=%q tree=%d self=%q", lastErr, treeSize, selfAddr)
	}
}

func TestDiscoveryQueryCache(t *testing.T) {
	d := NewDiscovery(defaultDiscoverySettings())
	if !d.validForQuery("k") {
		t.Fatalf("a fresh key should be queryable")
	}
	d.markQueried("k")
	if d.validForQuery("k") {
		t.Fatalf("a just-queried key should be cached")
	}
	d.mu.Lock()
	d.queried["k"] = time.Now().Add(-discoveryQueryCacheTTL - time.Minute)
	d.mu.Unlock()
	if !d.validForQuery("k") {
		t.Fatalf("an expired key should be queryable again")
	}
	if !strings.Contains(strings.Join([]string{"ok"}, ""), "ok") {
		t.Fatal("unreachable")
	}
}
