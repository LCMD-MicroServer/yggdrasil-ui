package main

import (
	"math"
	"strings"
	"testing"
)

func TestMergePeersKeepsExistingFirstDedupesAndCaps(t *testing.T) {
	existing := []string{"tls://a:1", "tls://b:2"}
	candidates := []string{" tls://b:2 ", "tls://c:3", "", "tls://d:4"}

	got := mergePeers(existing, candidates, 0)
	want := []string{"tls://a:1", "tls://b:2", "tls://c:3", "tls://d:4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("merge = %v, want %v", got, want)
	}

	capped := mergePeers(existing, candidates, 3)
	if len(capped) != 3 || capped[2] != "tls://c:3" {
		t.Fatalf("cap not applied: %v", capped)
	}
	if got := mergePeers(nil, nil, 5); len(got) != 0 {
		t.Fatalf("empty merge should stay empty: %v", got)
	}
}

func TestKeepUpPeersPreservesOrder(t *testing.T) {
	peers := []string{"a", "b", "c"}
	up := map[string]bool{"c": true, "a": true}
	got := keepUpPeers(peers, up)
	if strings.Join(got, ",") != "a,c" {
		t.Fatalf("keepUpPeers = %v", got)
	}
	if len(keepUpPeers(peers, map[string]bool{})) != 0 {
		t.Fatalf("nothing up should produce an empty list")
	}
}

func TestMinMeasuredLatencyIgnoresUnreachable(t *testing.T) {
	peers := []PublicPeer{
		{Address: "x", LatencyError: "timeout"},
		{Address: "y", LatencyMS: 0},
		{Address: "z", LatencyMS: 12.5},
		{Address: "w", LatencyMS: 4.25},
	}
	if got := minMeasuredLatency(peers); got != 4.25 {
		t.Fatalf("minMeasuredLatency = %v, want 4.25", got)
	}
	if got := minMeasuredLatency([]PublicPeer{{LatencyError: "x"}}); !math.IsInf(got, 1) {
		t.Fatalf("expected +Inf when nothing is measurable, got %v", got)
	}
	// A transparent proxy answering instantly must trip the plausibility check.
	proxy := []PublicPeer{{LatencyMS: 0.035}}
	if minMeasuredLatency(proxy) >= peerImplausibleLatencyMS {
		t.Fatalf("0.035ms should be flagged as implausible")
	}
}

func TestSwitchPeersRejectsEmptyCandidates(t *testing.T) {
	app := &App{}
	old := []string{"tls://keep:1"}
	applied, err := app.switchPeers(nil, old, nil)
	if err == nil {
		t.Fatalf("expected an error for an empty candidate list")
	}
	if strings.Join(applied, ",") != strings.Join(old, ",") {
		t.Fatalf("old peers must be preserved, got %v", applied)
	}
}
