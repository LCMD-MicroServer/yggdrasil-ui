package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const sampleProcNetDev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1234567   12345    0    0    0     0          0         0  1234567   12345    0    0    0     0       0          0
  eth0: 987654321  654321    2    7    0     0          0         0 123456789  543210    1    3    0     0       0          0
 ygg0:     2048      16    0    0    0     0          0         0    4096      32    0    0    0     0       0          0
docker0:        0       0    0    0    0     0          0         0       0       0    0    0    0     0       0          0
`

func TestParseNetDev(t *testing.T) {
	interfaces, err := parseNetDev(strings.NewReader(sampleProcNetDev))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(interfaces) != 4 {
		t.Fatalf("expected 4 interfaces, got %d: %+v", len(interfaces), interfaces)
	}

	byName := map[string]NetInterface{}
	for _, iface := range interfaces {
		byName[iface.Name] = iface
	}

	eth0, ok := byName["eth0"]
	if !ok {
		t.Fatalf("eth0 missing")
	}
	if eth0.RXBytes != 987654321 || eth0.TXBytes != 123456789 {
		t.Fatalf("unexpected eth0 bytes: %+v", eth0)
	}
	if eth0.RXErrors != 2 || eth0.RXDropped != 7 || eth0.TXErrors != 1 || eth0.TXDropped != 3 {
		t.Fatalf("unexpected eth0 error counters: %+v", eth0)
	}
	if eth0.TotalBytes() != 987654321+123456789 {
		t.Fatalf("unexpected total: %d", eth0.TotalBytes())
	}
	if !byName["lo"].Loopback {
		t.Fatalf("lo should be flagged as loopback")
	}
	if !byName["ygg0"].Overlay {
		t.Fatalf("ygg0 should be flagged as the overlay interface")
	}
	if byName["docker0"].Loopback || byName["docker0"].Overlay {
		t.Fatalf("docker0 should be neither loopback nor overlay")
	}
}

func TestParseNetDevSkipsMalformedLines(t *testing.T) {
	input := "Inter-|   Receive  |  Transmit\n" +
		"garbage without colon\n" +
		"broken: 1 2 3\n" + // too few fields
		"nan: a b c d e f g h i j k l m n o p\n" + // not numbers
		"good: 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16\n"
	interfaces, err := parseNetDev(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(interfaces) != 1 || interfaces[0].Name != "good" {
		t.Fatalf("expected only the well-formed line, got %+v", interfaces)
	}
}

func TestRatePerSecondHandlesResets(t *testing.T) {
	if got := ratePerSecond(1000, 2000, 2); got != 500 {
		t.Fatalf("expected 500 B/s, got %v", got)
	}
	if got := ratePerSecond(2000, 1000, 2); got != 0 {
		t.Fatalf("counter reset must yield 0, got %v", got)
	}
	if got := ratePerSecond(1000, 2000, 0); got != 0 {
		t.Fatalf("zero elapsed must yield 0, got %v", got)
	}
}

func writeCounters(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write counters: %v", err)
	}
}

func TestNetCollectorComputesRatesAndTotals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev")
	writeCounters(t, path, "  eth0: 1000 10 0 0 0 0 0 0 2000 20 0 0 0 0 0 0\n")

	collector := NewNetCollector(path)
	first := collector.Sample()
	if !first.Available {
		t.Fatalf("collector should be available: %+v", first)
	}
	if first.Interfaces[0].RXRateBps != 0 || first.Interfaces[0].TXRateBps != 0 {
		t.Fatalf("the first sample has nothing to compare against, rates must be 0: %+v", first.Interfaces[0])
	}

	time.Sleep(1100 * time.Millisecond)
	writeCounters(t, path, "  eth0: 3000 30 0 0 0 0 0 0 4000 40 0 0 0 0 0 0\n")

	second := collector.Sample()
	iface := second.Interfaces[0]
	if iface.RXRateBps <= 0 || iface.TXRateBps <= 0 {
		t.Fatalf("rates should be positive after a delta: %+v", iface)
	}
	// 2000 bytes over ~1.1s: allow a wide band for scheduler jitter.
	if iface.RXRateBps < 500 || iface.RXRateBps > 3000 {
		t.Fatalf("unexpected RX rate %v", iface.RXRateBps)
	}
	if second.Total.RXBytes != 3000 || second.Total.TXBytes != 4000 {
		t.Fatalf("total should sum every interface: %+v", second.Total)
	}
}

func TestNetCollectorSortsByTrafficAndHandlesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev")
	writeCounters(t, path, strings.Join([]string{
		"  quiet0: 10 1 0 0 0 0 0 0 10 1 0 0 0 0 0 0",
		"   busy0: 999999 1 0 0 0 0 0 0 999999 1 0 0 0 0 0 0",
		"   ygg0: 500 1 0 0 0 0 0 0 500 1 0 0 0 0 0 0",
	}, "\n")+"\n")

	collector := NewNetCollector(path)
	snapshot := collector.Sample()
	if got := snapshot.Interfaces[0].Name; got != "busy0" {
		t.Fatalf("busiest interface should come first, got %s", got)
	}
	if snapshot.InterfaceNum != 3 {
		t.Fatalf("unexpected interface count: %d", snapshot.InterfaceNum)
	}

	missing := NewNetCollector(filepath.Join(t.TempDir(), "nope"))
	snapshot = missing.Sample()
	if snapshot.Available {
		t.Fatalf("a missing procfs file must be reported as unavailable")
	}
	if snapshot.Error == "" {
		t.Fatalf("expected an explanatory error")
	}
}

// The real file must parse on Linux, so the monitor card has something to show.
func TestParseRealProcNetDev(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procfs is Linux-only")
	}
	interfaces, err := readNetDev(netDevPath)
	if err != nil {
		t.Skipf("cannot read %s: %v", netDevPath, err)
	}
	if len(interfaces) == 0 {
		t.Fatalf("expected at least one interface")
	}
	foundLoopback := false
	for _, iface := range interfaces {
		if iface.Name == "lo" {
			foundLoopback = true
		}
	}
	if !foundLoopback {
		t.Fatalf("loopback interface should be present: %+v", interfaces)
	}
}

func TestHandleInterfacesAppliesLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev")
	writeCounters(t, path, strings.Join([]string{
		"   busy0: 1000000 1 0 0 0 0 0 0 1000000 1 0 0 0 0 0 0",
		"   mid00: 500000 1 0 0 0 0 0 0 500000 1 0 0 0 0 0 0",
		"  quiet0: 1000 1 0 0 0 0 0 0 1000 1 0 0 0 0 0 0",
	}, "\n")+"\n")

	app := &App{netdev: NewNetCollector(path)}
	app.netdev.Sample()

	call := func(query string) (int, NetSnapshot) {
		t.Helper()
		rec := httptest.NewRecorder()
		app.handleInterfaces(rec, httptest.NewRequest(http.MethodGet, "/api/interfaces"+query, nil))
		var snapshot NetSnapshot
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
				t.Fatalf("decode response: %v", err)
			}
		}
		return rec.Code, snapshot
	}

	code, limited := call("?limit=2")
	if code != http.StatusOK {
		t.Fatalf("unexpected status %d", code)
	}
	if len(limited.Interfaces) != 2 || !limited.Truncated {
		t.Fatalf("limit should trim the list and flag it: %+v", limited)
	}
	if limited.InterfaceNum != 3 {
		t.Fatalf("interface_count must describe the whole machine: %d", limited.InterfaceNum)
	}
	// Totals are computed before trimming, so they still cover every interface.
	if limited.Total.RXBytes != 1000000+500000+1000 {
		t.Fatalf("totals must not be trimmed: %d", limited.Total.RXBytes)
	}
	if limited.Interfaces[0].Name != "busy0" {
		t.Fatalf("busiest interface should be first: %+v", limited.Interfaces[0])
	}

	code, full := call("?limit=0")
	if code != http.StatusOK || len(full.Interfaces) != 3 || full.Truncated {
		t.Fatalf("limit=0 must return everything: code=%d %+v", code, full)
	}

	if code, _ := call("?limit=abc"); code != http.StatusBadRequest {
		t.Fatalf("a malformed limit must be rejected, got %d", code)
	}
	if code, _ := call("?limit=-1"); code != http.StatusBadRequest {
		t.Fatalf("a negative limit must be rejected, got %d", code)
	}
}
