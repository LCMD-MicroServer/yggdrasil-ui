package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestMetricsRecordAndQuery(t *testing.T) {
	store, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		now := base.Add(time.Duration(i) * 5 * time.Second)
		store.Record(now, []MetricEntry{{Key: "rule-1", BytesIn: int64(i) * 100, BytesOut: int64(i) * 200, Connections: int64(i), Active: i}})
	}
	interval, series := store.Query("live", []string{"rule-1"})
	if interval != 5 {
		t.Fatalf("live interval = %d, want 5", interval)
	}
	samples := series["rule-1"]
	if len(samples) != 3 {
		t.Fatalf("live sample count = %d, want 3: %#v", len(samples), samples)
	}
	if samples[2].BytesIn != 200 || samples[2].Active != 2 {
		t.Fatalf("unexpected last sample: %#v", samples[2])
	}
}

func TestMetricsPersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	store, err := OpenMetrics(path)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		now := base.Add(time.Duration(i) * 60 * time.Second)
		store.Record(now, []MetricEntry{{Key: "rule-1", BytesIn: int64(i) * 100, Connections: int64(i)}})
	}
	store.Close()

	reopened, err := OpenMetrics(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	_, series := reopened.Query("day", []string{"rule-1"})
	samples := series["rule-1"]
	if len(samples) != 3 {
		t.Fatalf("persisted day sample count = %d, want 3: %#v", len(samples), samples)
	}
}

func TestMetricsRemove(t *testing.T) {
	store, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store.Record(now, []MetricEntry{{Key: "rule-1", BytesIn: 10}})
	store.Remove("rule-1")
	_, series := store.Query("live", []string{"rule-1"})
	if _, ok := series["rule-1"]; ok {
		t.Fatal("rule-1 should be removed from series")
	}
}

func TestMetricsUnknownWindow(t *testing.T) {
	store, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	interval, series := store.Query("bogus", nil)
	if interval != 0 || series != nil {
		t.Fatalf("bogus window should return zero: interval=%d series=%v", interval, series)
	}
}

func TestMetricsSamplerAggregates(t *testing.T) {
	store, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sampler := &MetricsSampler{
		store: store,
		rules: func() []RuleMetric {
			return []RuleMetric{
				{Key: "r1", BytesIn: 100, BytesOut: 50, Connections: 3, Active: 2},
				{Key: "r2", BytesIn: 40, BytesOut: 10, Connections: 1, Active: 1},
			}
		},
		node: func() (int64, int64, bool) { return 1000, 500, true },
	}
	sampler.sample(time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC))
	_, series := store.Query("live", nil)
	for _, key := range []string{"r1", "r2", "__all__", "__node__"} {
		if _, ok := series[key]; !ok {
			t.Fatalf("missing series %q: %#v", key, series)
		}
	}
	if series["__all__"][0].BytesIn != 140 {
		t.Fatalf("__all__ bytes_in = %d, want 140", series["__all__"][0].BytesIn)
	}
}

func TestPruneSamples(t *testing.T) {
	samples := []Sample{{T: 100}, {T: 200}, {T: 200}, {T: 900}}
	out := pruneSamples(samples, 500, 60*time.Second, 10)
	if len(out) != 3 || out[0].T != 100 || out[1].T != 200 || out[2].T != 900 {
		t.Fatalf("unexpected pruned samples: %#v", out)
	}
}

func TestEventLogRoundTripAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	log, err := OpenEventLog(path)
	if err != nil {
		t.Fatal(err)
	}
	log.Append("info", "rule", "create a")
	log.Append("warn", "peers", "reload failed")
	log.Close()

	reopened, err := OpenEventLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events := reopened.List(10)
	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2", len(events))
	}
	if events[0].Message != "reload failed" || events[1].Message != "create a" {
		t.Fatalf("events not newest-first: %#v", events)
	}
}

func TestEventLogCapacity(t *testing.T) {
	log, err := OpenEventLog(filepath.Join(t.TempDir(), "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	for i := 0; i < eventCapacity+10; i++ {
		log.Append("info", "system", "tick")
	}
	if got := len(log.List(0)); got != eventCapacity {
		t.Fatalf("event capacity = %d, want %d", got, eventCapacity)
	}
}

func TestConnRingNewestFirst(t *testing.T) {
	ring := newConnRing(3)
	for _, remote := range []string{"a", "b", "c", "d"} {
		ring.add(connRecord{Remote: remote})
	}
	list := ring.list()
	if len(list) != 3 || list[0].Remote != "d" || list[2].Remote != "b" {
		t.Fatalf("unexpected ring list: %#v", list)
	}
}

func TestNodeCollectorParsing(t *testing.T) {
	var self yggSelf
	if err := unmarshalYggJSON([]byte(`{"build_version":"0.5.14","address":"200:1:2:3::1","subnet":"300:1:2:3::/64","routing_entries":42}`), &self); err != nil {
		t.Fatal(err)
	}
	if self.Address != "200:1:2:3::1" || self.Subnet != "300:1:2:3::/64" || self.RoutingEntries != 42 {
		t.Fatalf("unexpected self: %#v", self)
	}

	var peers struct {
		Peers []yggPeer `json:"peers"`
	}
	raw := `{"peers":[{"remote":"tls://peer.example:443","address":"200:111::1","port":0,"uptime":3600.5,"latency":12345678,"bytes_recvd":100,"bytes_sent":200,"rate_recvd":10,"rate_sent":20,"up":true,"inbound":false}]}`
	if err := unmarshalYggJSON([]byte(raw), &peers); err != nil {
		t.Fatal(err)
	}
	if len(peers.Peers) != 1 {
		t.Fatalf("peer count = %d", len(peers.Peers))
	}
	nodePeers := toNodePeers(peers.Peers)
	if nodePeers[0].IP != "200:111::1" || nodePeers[0].Source != "tls://peer.example:443" || nodePeers[0].Uptime != 3600.5 || !nodePeers[0].Up {
		t.Fatalf("unexpected node peer: %#v", nodePeers[0])
	}
	if nodePeers[0].LatencyMS != 12.345678 {
		t.Fatalf("latency ms = %v, want 12.345678", nodePeers[0].LatencyMS)
	}

	var sessions struct {
		Sessions []yggPeer `json:"sessions"`
	}
	if err := unmarshalYggJSON([]byte(`{"sessions":[{"address":"200:333::3","uptime":120.5}]}`), &sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions.Sessions) != 1 {
		t.Fatalf("unexpected sessions: %#v", sessions.Sessions)
	}

	var bw struct {
		Bw struct {
			BytesIn  int64 `json:"bytesIn"`
			BytesOut int64 `json:"bytesOut"`
		} `json:"bw"`
	}
	if err := unmarshalYggJSON([]byte(`{"bw":{"bytesIn":123,"bytesOut":456}}`), &bw); err != nil {
		t.Fatal(err)
	}
	if bw.Bw.BytesIn != 123 || bw.Bw.BytesOut != 456 {
		t.Fatalf("unexpected bw: %#v", bw.Bw)
	}
}

func TestNodeCollectorAggregatesPeerBandwidth(t *testing.T) {
	c := NewNodeCollector("unix:///tmp/nonexistent.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	peers := []yggPeer{
		{RXBytes: 1000, TXBytes: 500, RXRate: 100, TXRate: 50},
		{RXBytes: 300, TXBytes: 200, RXRate: 30, TXRate: 20},
	}
	snap := NodeSnapshot{}
	c.applyBandwidth(ctx, &snap, peers)
	if snap.BytesIn != 1300 || snap.BytesOut != 700 || snap.InRateBps != 130 || snap.OutRateBps != 70 {
		t.Fatalf("unexpected aggregated bandwidth: %#v", snap)
	}
}

func TestUnmarshalYggJSONWithNoise(t *testing.T) {
	data := []byte("2026/08/03 12:00:00 Connecting to UNIX socket\n{\"peers\":[{\"ip\":\"200::1\"}]}")
	var env struct {
		Peers []yggPeer `json:"peers"`
	}
	if err := unmarshalYggJSON(data, &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Peers) != 1 {
		t.Fatalf("unexpected peers: %#v", env.Peers)
	}
}

func TestForwarderTracksConnection(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("pong"))
	}()
	f := &forwarder{
		rule:      Rule{TargetHost: "127.0.0.1", TargetPort: target.Addr().(*net.TCPAddr).Port},
		startedAt: time.Now().UTC(),
		conns:     newConnRing(50),
	}
	f.lastError.Store("")
	inServer, inClient := net.Pipe()
	go proxyConnection(t.Context(), inServer, f)
	_, _ = inClient.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := inClient.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = inClient.Close()
	deadline := time.Now().Add(2 * time.Second)
	for f.active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.active.Load() != 0 {
		t.Fatalf("active not drained: %d", f.active.Load())
	}
	if f.connections.Load() != 1 {
		t.Fatalf("connections = %d, want 1", f.connections.Load())
	}
	if f.bytesIn.Load() == 0 || f.bytesOut.Load() == 0 {
		t.Fatalf("expected non-zero bytes: in=%d out=%d", f.bytesIn.Load(), f.bytesOut.Load())
	}
	if f.lastActivity.Load() == 0 {
		t.Fatal("last activity not set")
	}
	records := f.conns.list()
	if len(records) != 1 {
		t.Fatalf("conn records = %d, want 1", len(records))
	}
	if records[0].BytesIn == 0 || records[0].EndedAt < records[0].StartedAt {
		t.Fatalf("bad connection record: %#v", records[0])
	}
}

func TestYggFatalError(t *testing.T) {
	message := yggFatalError([]byte("2026/08/03 17:42:10 Connecting to UNIX socket /run/yggdrasil/admin.sock\n2026/08/03 17:42:10 Fatal error: dial unix /run/yggdrasil/admin.sock: connect: no such file or directory\n"))
	if message != "dial unix /run/yggdrasil/admin.sock: connect: no such file or directory" {
		t.Fatalf("unexpected fatal message: %q", message)
	}
	if got := yggFatalError([]byte(`{"self":{"ip":"200::1"}}`)); got != "" {
		t.Fatalf("clean output should not be fatal: %q", got)
	}
	if got := yggFatalError([]byte("Fatal error:")); got != "yggdrasilctl reported a fatal error" {
		t.Fatalf("empty fatal message: %q", got)
	}
}

func TestNodeCollectorFailureEventThreshold(t *testing.T) {
	var messages []string
	c := NewNodeCollector("unix:///tmp/nonexistent.sock")
	c.SetOnError(func(msg string) { messages = append(messages, msg) })
	snap := NodeSnapshot{UpdatedAt: time.Now().UTC()}
	c.recordFailure(snap, "boom")
	if len(messages) != 0 {
		t.Fatalf("first failure should not emit event: %v", messages)
	}
	c.recordFailure(snap, "boom")
	if len(messages) != 1 {
		t.Fatalf("second failure should emit event: %v", messages)
	}
	c.recordFailure(snap, "boom")
	if len(messages) != 1 {
		t.Fatalf("subsequent failures must not re-emit: %v", messages)
	}
	c.recordSuccess(snap)
	c.recordFailure(snap, "boom")
	if len(messages) != 1 {
		t.Fatalf("failure after recovery must not emit before threshold: %v", messages)
	}
	c.recordFailure(snap, "boom")
	if len(messages) != 2 {
		t.Fatalf("failure after recovery should emit at threshold: %v", messages)
	}
}

func TestWaitForNodeSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	go func() {
		time.Sleep(200 * time.Millisecond)
		if ln, err := net.Listen("unix", path); err == nil {
			time.Sleep(2 * time.Second)
			_ = ln.Close()
		}
	}()
	waitForNodeSocket(ctx, "unix://"+path, 2*time.Second)
	if time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("waitForNodeSocket did not return after socket appeared")
	}

	missing := filepath.Join(t.TempDir(), "missing.sock")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel2()
	waitForNodeSocket(ctx2, "unix://"+missing, 5*time.Second)
	if ctx2.Err() == nil {
		t.Fatal("waitForNodeSocket should block until timeout for a missing socket")
	}

	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	waitForNodeSocket(ctx3, "tcp://localhost:9001", 5*time.Second)
	if ctx3.Err() != nil {
		t.Fatal("non-unix endpoint should return immediately")
	}
}
