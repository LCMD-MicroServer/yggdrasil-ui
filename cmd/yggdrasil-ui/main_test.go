package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func freeTCP6Port(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.json")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Save(Rule{Name: "Web", ListenPort: 8081, TargetHost: "web", TargetPort: 80})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	rules := loaded.List()
	if len(rules) != 1 || rules[0].ID != saved.ID || rules[0].TargetHost != "web" {
		t.Fatalf("unexpected rules: %#v", rules)
	}
}

func TestPeerConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yggdrasil.conf")
	initial := []byte(`{"Peers":["tls://old.example:1"],"AdminListen":"unix:///run/yggdrasil/admin.sock"}`)
	if err := os.WriteFile(path, initial, 0600); err != nil {
		t.Fatal(err)
	}
	peers, err := readPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 1 || peers[0] != "tls://old.example:1" {
		t.Fatalf("unexpected peers: %#v", peers)
	}
	normalized, err := normalizePeers([]string{" tls://new.example:2 ", "tls://new.example:2", "tcp://peer.example:3"})
	if err != nil {
		t.Fatal(err)
	}
	if err := writePeers(path, normalized); err != nil {
		t.Fatal(err)
	}
	peers, err = readPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(peers), 2; got != want {
		t.Fatalf("peer count = %d, want %d: %#v", got, want, peers)
	}
}

func TestPeerCandidateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-candidates.json")
	candidates := []PeerCandidate{
		{Address: " tls://example.org:443 ", Source: "publicpeers", Country: "japan", Enabled: true, Latency: "1.3 ms", LatencyMS: 1.25, Measured: true},
		{Address: "tls://example.org:443", Source: "duplicate"},
	}
	if err := writePeerCandidates(path, candidates); err != nil {
		t.Fatal(err)
	}
	loaded, err := readPeerCandidates(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Address != "tls://example.org:443" || !loaded[0].Enabled || loaded[0].Latency != "1.3 ms" || loaded[0].LatencyMS != 1.25 {
		t.Fatalf("unexpected candidates: %#v", loaded)
	}
}

func TestNormalizePeersRejectsEmpty(t *testing.T) {
	_, err := normalizePeers([]string{"", "   "})
	if err == nil {
		t.Fatal("expected empty peer list to be rejected")
	}
}

func TestParsePublicPeersHTML(t *testing.T) {
	html := `<table><thead><tr><th id='country'>japan</th><th>status</th></tr></thead><tbody>
<tr class='statusgood'><td id='address'>tls://jp.example:1234</td><td id='status'>online 1 week+</td><td id='reliability'>100%</td></tr>
<tr class='statusdown'><td id='address'>tls://down.example:1234</td><td id='status'>offline</td><td id='reliability'>0%</td></tr>
</tbody><thead><tr><th id='country'>singapore</th></tr></thead><tbody>
<tr class='statusgood'><td id='address'>tcp://sg.example:4321</td><td id='status'>online 1 day</td><td id='reliability'>98%</td></tr>
</tbody></table>`
	peers := parsePublicPeersHTML(html)
	if len(peers) != 2 {
		t.Fatalf("peer count = %d: %#v", len(peers), peers)
	}
	if peers[0].Country != "japan" || peers[0].Address != "tls://jp.example:1234" || peers[0].Reliability != 100 {
		t.Fatalf("unexpected first peer: %#v", peers[0])
	}
}

func TestPeerHostPort(t *testing.T) {
	hostPort, err := peerHostPort("tls://example.org:443")
	if err != nil {
		t.Fatal(err)
	}
	if hostPort != "example.org:443" {
		t.Fatalf("hostPort = %q", hostPort)
	}
	if isTCPPeer("quic://example.org:443") {
		t.Fatal("quic peer should not be TCP measurable")
	}
}

func TestSortMeasuredPeers(t *testing.T) {
	peers := []PublicPeer{
		{Address: "tls://slow.example:1", LatencyMS: 80},
		{Address: "quic://skip.example:1", LatencyError: "protocol is not TCP measurable"},
		{Address: "tls://fast.example:1", LatencyMS: 10},
	}
	sortMeasuredPeers(peers)
	if peers[0].Address != "tls://fast.example:1" || peers[2].LatencyError == "" {
		t.Fatalf("unexpected order: %#v", peers)
	}
}

func TestPeerNotConfiguredErrorIsIgnored(t *testing.T) {
	err := errors.New("exit status 1: Admin socket returned an error: peer is not configured")
	if !isPeerNotConfiguredError(err) {
		t.Fatal("expected peer is not configured error to be ignored")
	}
}

func TestDurationMSKeepsSubMillisecondPrecision(t *testing.T) {
	got := durationMS(450 * time.Microsecond)
	if got != 0.45 {
		t.Fatalf("durationMS = %v, want 0.45", got)
	}
}

func TestValidateRuleBlocksLoopback(t *testing.T) {
	err := validateRule(Rule{Name: "bad", ListenPort: 80, TargetHost: "127.0.0.1", TargetPort: 8080})
	if err == nil {
		t.Fatal("expected loopback target to be rejected")
	}
}

func TestManagerForwardsTCP(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err == nil {
			defer conn.Close()
			buf := make([]byte, 4)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte("pong"))
		}
	}()
	// Unit coverage for the transport uses a direct proxy connection because
	// production listeners intentionally require a real Yggdrasil IPv6 address.
	inServer, inClient := net.Pipe()
	f := &forwarder{rule: Rule{TargetHost: "127.0.0.1", TargetPort: target.Addr().(*net.TCPAddr).Port}}
	f.lastError.Store("")
	go proxyConnection(t.Context(), inServer, f)
	_, _ = inClient.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := inClient.Read(buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "pong" {
		t.Fatalf("got %q", buf)
	}
}

func TestManagerRestartsDeadForwarder(t *testing.T) {
	manager := NewManager()
	manager.SetAddress("::1")
	rule := Rule{ID: "rule-1", Name: "Web", ListenPort: freeTCP6Port(t), TargetHost: "example.com", TargetPort: 80, Enabled: true}
	if err := manager.Start(rule); err != nil {
		t.Fatal(err)
	}
	manager.mu.RLock()
	f := manager.forwarders[rule.ID]
	manager.mu.RUnlock()
	if f == nil {
		t.Fatal("forwarder was not started")
	}
	_ = f.listener.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(manager.RunningIDs()) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(manager.RunningIDs()) != 0 {
		t.Fatal("dead forwarder was not cleaned up")
	}
	if err := manager.Start(rule); err != nil {
		t.Fatalf("restart failed: %v", err)
	}
	if len(manager.RunningIDs()) != 1 {
		t.Fatal("forwarder was not restarted")
	}
	manager.StopAll()
}

func TestWatchAddressReconcilesRules(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTCP6Port(t)
	rule, err := store.Save(Rule{Name: "Web", ListenPort: port, TargetHost: "example.com", TargetPort: 80, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	addressFile := filepath.Join(dir, "address")
	if err := os.WriteFile(addressFile, []byte("::1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &App{store: store, manager: NewManager(), addressFile: addressFile, statusFile: filepath.Join(dir, "status")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchAddress(ctx, app)

	waitFor(t, func() bool { return len(app.manager.RunningIDs()) == 1 })

	// Simulate the listener dying; reconciliation must bring it back.
	app.manager.mu.RLock()
	f := app.manager.forwarders[rule.ID]
	app.manager.mu.RUnlock()
	if f == nil {
		t.Fatal("rule was not started")
	}
	_ = f.listener.Close()
	waitFor(t, func() bool { return len(app.manager.RunningIDs()) == 0 })
	waitFor(t, func() bool { return len(app.manager.RunningIDs()) == 1 })

	// Disabling the rule must stop the listener.
	rule.Enabled = false
	if _, err := store.Save(rule); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(app.manager.RunningIDs()) == 0 })
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition was not met in time")
}

func TestRuleAPIWithoutNetwork(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := &App{store: store, manager: NewManager(), addressFile: filepath.Join(t.TempDir(), "address"), statusFile: filepath.Join(t.TempDir(), "status")}
	body, _ := json.Marshal(Rule{Name: "Web", ListenPort: 8081, TargetHost: "web", TargetPort: 80, Enabled: false})
	req := httptest.NewRequest(http.MethodPost, "/api/rules", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/rules", nil)
	rec = httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"name":"Web"`)) {
		t.Fatalf("list response = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHealthcheckHostPort(t *testing.T) {
	cases := map[string]string{
		":38080":         "127.0.0.1:38080",
		"0.0.0.0:38080":  "127.0.0.1:38080",
		"127.0.0.1:1234": "127.0.0.1:1234",
		"[::]:38080":     "127.0.0.1:38080",
		"[::1]:38080":    "[::1]:38080",
	}
	for listen, want := range cases {
		if got := healthcheckHostPort(listen); got != want {
			t.Fatalf("healthcheckHostPort(%q) = %q, want %q", listen, got, want)
		}
	}
	// A malformed address must fall back to the default port rather than panic.
	if got := healthcheckHostPort("nonsense"); got != "127.0.0.1:"+defaultListenPort {
		t.Fatalf("fallback = %q", got)
	}
}
