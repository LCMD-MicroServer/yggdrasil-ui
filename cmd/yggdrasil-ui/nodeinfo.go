package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	nodePollInterval          = 15 * time.Second
	nodeFailureEventThreshold = 2
	// nodeSocketWaitTimeout bounds how long the collector waits for the admin
	// socket to appear before polling, avoiding a spurious failure right after
	// the node address becomes ready.
	nodeSocketWaitTimeout = 30 * time.Second
)

// NodePeer describes one currently connected Yggdrasil peer.
type NodePeer struct {
	IP        string  `json:"ip"`
	Uptime    float64 `json:"uptime"`
	Source    string  `json:"source"`
	Up        bool    `json:"up"`
	Inbound   bool    `json:"inbound"`
	LatencyMS float64 `json:"latency_ms,omitempty"`
}

// NodeSnapshot is a recent view of the local Yggdrasil node.
type NodeSnapshot struct {
	Available    bool       `json:"available"`
	Address      string     `json:"address"`
	Subnet       string     `json:"subnet"`
	Uptime       int64      `json:"uptime"`
	BytesIn      int64      `json:"bytes_in"`
	BytesOut     int64      `json:"bytes_out"`
	InRateBps    float64    `json:"in_rate_bps,omitempty"`
	OutRateBps   float64    `json:"out_rate_bps,omitempty"`
	Peers        []NodePeer `json:"peers"`
	SessionCount int        `json:"session_count"`
	RouteCount   int        `json:"route_count"`
	UpdatedAt    time.Time  `json:"updated_at"`
	Error        string     `json:"error,omitempty"`
}

// yggSelf matches the getSelf admin response.
type yggSelf struct {
	Address        string `json:"address"`
	Subnet         string `json:"subnet"`
	RoutingEntries uint64 `json:"routing_entries"`
}

// yggPeer matches one entry of the getPeers admin response.
type yggPeer struct {
	URI     string  `json:"remote"`
	Address string  `json:"address"`
	Uptime  float64 `json:"uptime"`
	Latency float64 `json:"latency"`
	RXBytes int64   `json:"bytes_recvd"`
	TXBytes int64   `json:"bytes_sent"`
	RXRate  int64   `json:"rate_recvd"`
	TXRate  int64   `json:"rate_sent"`
	Up      bool    `json:"up"`
	Inbound bool    `json:"inbound"`
}

// NodeCollector periodically queries the Yggdrasil admin socket for node health.
type NodeCollector struct {
	mu           sync.RWMutex
	endpoint     string
	snapshot     NodeSnapshot
	lastBytesIn  int64
	lastBytesOut int64
	lastBwAt     time.Time
	firstSeen    time.Time
	failStreak   int
	onError      func(string)
}

func NewNodeCollector(endpoint string) *NodeCollector {
	return &NodeCollector{endpoint: endpoint}
}

func (c *NodeCollector) SetOnError(fn func(string)) { c.onError = fn }

// Poll queries the admin socket and updates the cached snapshot.
func (c *NodeCollector) Poll(ctx context.Context) {
	snap := NodeSnapshot{UpdatedAt: time.Now().UTC()}
	if c.endpoint == "" {
		snap.Error = "admin endpoint is not configured"
		c.recordFailure(snap, snap.Error)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	self, err := c.querySelf(ctx)
	if err != nil {
		snap.Error = err.Error()
		c.recordFailure(snap, err.Error())
		return
	}
	snap.Address = self.Address
	snap.Subnet = self.Subnet

	var peers []yggPeer
	if got, err := c.queryPeers(ctx); err == nil {
		peers = got
		snap.Peers = toNodePeers(got)
	}
	if sessions, err := c.querySessions(ctx); err == nil {
		snap.SessionCount = len(sessions)
	}
	// getRoutes does not exist on yggdrasil 0.5.x; fall back to getSelf
	// routing_entries so the route count still works across versions.
	if routes, err := c.queryRoutes(ctx); err == nil {
		snap.RouteCount = routes
	} else if self.RoutingEntries > 0 {
		snap.RouteCount = int(self.RoutingEntries)
	}
	c.applyBandwidth(ctx, &snap, peers)
	c.recordSuccess(snap)
}

// applyBandwidth uses interface counters when the admin socket exposes
// getBandwidth (newer yggdrasil), otherwise it aggregates per-peer counters.
func (c *NodeCollector) applyBandwidth(ctx context.Context, snap *NodeSnapshot, peers []yggPeer) {
	if bw, err := c.queryBandwidth(ctx); err == nil {
		now := time.Now().UTC()
		if !c.lastBwAt.IsZero() {
			if dt := now.Sub(c.lastBwAt).Seconds(); dt > 0 {
				snap.InRateBps = float64(bw.BytesIn-c.lastBytesIn) / dt
				snap.OutRateBps = float64(bw.BytesOut-c.lastBytesOut) / dt
				if snap.InRateBps < 0 {
					snap.InRateBps = 0
				}
				if snap.OutRateBps < 0 {
					snap.OutRateBps = 0
				}
			}
		}
		c.lastBytesIn = bw.BytesIn
		c.lastBytesOut = bw.BytesOut
		c.lastBwAt = now
		snap.BytesIn = bw.BytesIn
		snap.BytesOut = bw.BytesOut
		return
	}
	var bytesIn, bytesOut, rateIn, rateOut int64
	for _, p := range peers {
		bytesIn += p.RXBytes
		bytesOut += p.TXBytes
		rateIn += p.RXRate
		rateOut += p.TXRate
	}
	snap.BytesIn = bytesIn
	snap.BytesOut = bytesOut
	snap.InRateBps = float64(rateIn)
	snap.OutRateBps = float64(rateOut)
}

func toNodePeers(peers []yggPeer) []NodePeer {
	out := make([]NodePeer, 0, len(peers))
	for _, p := range peers {
		node := NodePeer{
			IP:      p.Address,
			Uptime:  p.Uptime,
			Source:  p.URI,
			Up:      p.Up,
			Inbound: p.Inbound,
		}
		if p.Latency > 0 {
			node.LatencyMS = p.Latency / 1e6
		}
		out = append(out, node)
	}
	return out
}

// NodeCumulative exposes the current byte counters for the metrics sampler.
func (c *NodeCollector) NodeCumulative() (bytesIn, bytesOut int64, ok bool) {
	snap := c.Snapshot()
	return snap.BytesIn, snap.BytesOut, snap.Available
}

func (c *NodeCollector) Snapshot() NodeSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

func (c *NodeCollector) recordSuccess(snap NodeSnapshot) {
	c.mu.Lock()
	c.failStreak = 0
	now := time.Now().UTC()
	if c.firstSeen.IsZero() || (c.snapshot.Address != "" && c.snapshot.Address != snap.Address) {
		c.firstSeen = now
	}
	snap.Available = true
	snap.Uptime = int64(now.Sub(c.firstSeen).Seconds())
	c.snapshot = snap
	c.mu.Unlock()
}

func (c *NodeCollector) recordFailure(snap NodeSnapshot, msg string) {
	c.mu.Lock()
	c.failStreak++
	c.snapshot.Available = false
	c.snapshot.Error = msg
	c.snapshot.UpdatedAt = snap.UpdatedAt
	emit := c.failStreak == nodeFailureEventThreshold
	c.mu.Unlock()
	if emit && c.onError != nil {
		c.onError(msg)
	}
}

func (c *NodeCollector) querySelf(ctx context.Context) (yggSelf, error) {
	raw, err := runYggdrasilJSON(ctx, c.endpoint, "getSelf")
	if err != nil {
		return yggSelf{}, err
	}
	var env yggSelf
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return yggSelf{}, err
	}
	return env, nil
}

func (c *NodeCollector) queryPeers(ctx context.Context) ([]yggPeer, error) {
	raw, err := runYggdrasilJSON(ctx, c.endpoint, "getPeers")
	if err != nil {
		return nil, err
	}
	var env struct {
		Peers []yggPeer `json:"peers"`
	}
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return nil, err
	}
	return env.Peers, nil
}

func (c *NodeCollector) querySessions(ctx context.Context) ([]yggPeer, error) {
	raw, err := runYggdrasilJSON(ctx, c.endpoint, "getSessions")
	if err != nil {
		return nil, err
	}
	var env struct {
		Sessions []yggPeer `json:"sessions"`
	}
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return nil, err
	}
	return env.Sessions, nil
}

func (c *NodeCollector) queryRoutes(ctx context.Context) (int, error) {
	raw, err := runYggdrasilJSON(ctx, c.endpoint, "getRoutes")
	if err != nil {
		return 0, err
	}
	var env struct {
		Routes []json.RawMessage `json:"routes"`
	}
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return 0, err
	}
	return len(env.Routes), nil
}

func (c *NodeCollector) queryBandwidth(ctx context.Context) (struct{ BytesIn, BytesOut int64 }, error) {
	raw, err := runYggdrasilJSON(ctx, c.endpoint, "getBandwidth")
	if err != nil {
		return struct{ BytesIn, BytesOut int64 }{}, err
	}
	var env struct {
		Bw struct {
			BytesIn  int64 `json:"bytesIn"`
			BytesOut int64 `json:"bytesOut"`
		} `json:"bw"`
	}
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return struct{ BytesIn, BytesOut int64 }{}, err
	}
	return struct{ BytesIn, BytesOut int64 }{BytesIn: env.Bw.BytesIn, BytesOut: env.Bw.BytesOut}, nil
}

// waitForNodeSocket blocks until the Yggdrasil admin socket exists or the
// timeout elapses. Polling before the socket appears only produces a spurious
// "node info unavailable" failure right after the node address becomes ready.
func waitForNodeSocket(ctx context.Context, endpoint string, timeout time.Duration) {
	if !strings.HasPrefix(endpoint, "unix://") {
		return
	}
	path := strings.TrimPrefix(endpoint, "unix://")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// runYggdrasilJSON runs yggdrasilctl in JSON mode and returns raw output.
// Some builds of yggdrasilctl print fatal errors to stdout and still exit 0,
// so a fatal line in the output is treated as an error too.
func runYggdrasilJSON(ctx context.Context, endpoint string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmdArgs := append([]string{"-json", "-endpoint=" + endpoint}, args...)
	cmd := exec.CommandContext(ctx, "yggdrasilctl", cmdArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("yggdrasilctl %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	if fatal := yggFatalError(output); fatal != "" {
		return nil, fmt.Errorf("%s", fatal)
	}
	return output, nil
}

// yggFatalError extracts the message after a "Fatal error:" line, which
// yggdrasilctl may print to stdout while still exiting successfully.
func yggFatalError(output []byte) string {
	idx := strings.Index(string(output), "Fatal error:")
	if idx < 0 {
		return ""
	}
	message := strings.TrimSpace(string(output)[idx+len("Fatal error:"):])
	if message == "" {
		return "yggdrasilctl reported a fatal error"
	}
	return message
}

func unmarshalYggJSON(data []byte, v any) error {
	if err := json.Unmarshal(data, v); err == nil {
		return nil
	}
	start := bytes.IndexByte(data, '{')
	end := bytes.LastIndexByte(data, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal(data[start:end+1], v); err == nil {
			return nil
		}
	}
	return fmt.Errorf("invalid yggdrasilctl output: %s", strings.TrimSpace(string(data)))
}
