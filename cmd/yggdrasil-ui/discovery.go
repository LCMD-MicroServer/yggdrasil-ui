package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Marker a node puts in its yggdrasil NodeInfo so siblings recognise it.
	discoveryMarkerKey = "yggdrasil-ui"

	discoveryDefaultInterval = 5
	discoveryMinInterval     = 1
	discoveryDefaultMaxNodes = 25
	discoveryMaxNodesLimit   = 200
	// Per-node NodeInfo round trip; each one goes over the overlay.
	discoveryNodeTimeout = 6 * time.Second
	// Do not ask the same node again within this window.
	discoveryQueryCacheTTL = 30 * time.Minute
	// Forget instances not seen for this long.
	discoveryInstanceTTL = 24 * time.Hour
	// How many discovered peers one cycle may add at most.
	discoveryMaxNewPeers = 3
	// How many lobby endpoints one cycle may contact.
	discoveryMaxLobbyTargets = 8
)

// DiscoverySettings controls the sibling-instance discovery loop.
type DiscoverySettings struct {
	Enabled bool `json:"enabled"`
	// AutoConnect adds a discovered instance's advertised peering URI.
	// Off by default: it changes the peer list.
	AutoConnect     bool `json:"auto_connect"`
	IntervalMinutes int  `json:"interval_minutes"`
	MaxNodesPerRun  int  `json:"max_nodes_per_run"`
	// Seeds are sibling yggdrasil addresses used as gossip starting points.
	// One address is enough: each response carries the contact's own list.
	Seeds []string `json:"seeds,omitempty"`
	// LobbyPort is the app's management port reachable over yggdrasil.
	LobbyPort int `json:"lobby_port,omitempty"`
}

func defaultDiscoverySettings() DiscoverySettings {
	return DiscoverySettings{
		Enabled:         true,
		AutoConnect:     false,
		IntervalMinutes: discoveryDefaultInterval,
		MaxNodesPerRun:  discoveryDefaultMaxNodes,
		Seeds:           []string{},
		LobbyPort:       defaultListenPortNumber,
	}
}

func normalizeDiscoverySettings(s DiscoverySettings) (DiscoverySettings, error) {
	if s.IntervalMinutes == 0 {
		s.IntervalMinutes = discoveryDefaultInterval
	}
	if s.IntervalMinutes < discoveryMinInterval {
		return s, fmt.Errorf("interval_minutes must be at least %d", discoveryMinInterval)
	}
	if s.MaxNodesPerRun == 0 {
		s.MaxNodesPerRun = discoveryDefaultMaxNodes
	}
	if s.MaxNodesPerRun < 1 {
		return s, errors.New("max_nodes_per_run must be at least 1")
	}
	if s.MaxNodesPerRun > discoveryMaxNodesLimit {
		s.MaxNodesPerRun = discoveryMaxNodesLimit
	}
	if s.LobbyPort == 0 {
		s.LobbyPort = defaultListenPortNumber
	}
	if s.LobbyPort < 1 || s.LobbyPort > 65535 {
		return s, errors.New("lobby_port must be between 1 and 65535")
	}
	seeds := make([]string, 0, len(s.Seeds))
	for _, seed := range s.Seeds {
		seed = strings.TrimSpace(seed)
		if seed == "" {
			continue
		}
		if net.ParseIP(seed) == nil {
			return s, fmt.Errorf("seed %q is not an IP address", seed)
		}
		seeds = append(seeds, seed)
	}
	s.Seeds = seeds
	return s, nil
}

// DiscoveredInstance is another node that advertises yggdrasil-ui.
type DiscoveredInstance struct {
	PublicKey string `json:"public_key"`
	Address   string `json:"address"`
	Name      string `json:"name,omitempty"`
	PeerURI   string `json:"peer_uri,omitempty"`
	Jumper    bool   `json:"jumper"`
	Connected bool   `json:"connected"`
	// Source says how the instance was learned: "tree" or "lobby".
	Source    string    `json:"source,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	SeenAt    time.Time `json:"seen_at"`
}

// nodeInfo is the self-declared blob a node publishes.
type nodeInfo struct {
	IsInstance bool
	Name       string
	PeerURI    string
	Jumper     bool
}

func infoFlag(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.TrimSpace(t) != ""
	case float64:
		return t != 0
	}
	return false
}

// parseNodeInfo reads the marker fields out of a NodeInfo blob. A node without
// NodeInfo yields an empty result, which simply is not an instance.
func parseNodeInfo(raw []byte) nodeInfo {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nodeInfo{}
	}
	info := nodeInfo{}
	if v, ok := payload[discoveryMarkerKey]; ok {
		info.IsInstance = infoFlag(v)
	}
	if v, ok := payload["name"].(string); ok {
		info.Name = strings.TrimSpace(v)
	}
	if v, ok := payload["peer"].(string); ok {
		info.PeerURI = strings.TrimSpace(v)
	}
	if v, ok := payload["jumper"]; ok {
		info.Jumper = infoFlag(v)
	}
	return info
}

// Discovery holds the discovery state.
type Discovery struct {
	mu        sync.RWMutex
	settings  DiscoverySettings
	instances map[string]DiscoveredInstance
	queried   map[string]time.Time
	lastRun   time.Time
	lastError string
	treeSize  int
	selfAddr  string
}

func NewDiscovery(settings DiscoverySettings) *Discovery {
	return &Discovery{
		settings:  settings,
		instances: map[string]DiscoveredInstance{},
		queried:   map[string]time.Time{},
	}
}

func (d *Discovery) Settings() DiscoverySettings {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.settings
}

func (d *Discovery) ApplySettings(settings DiscoverySettings) {
	d.mu.Lock()
	d.settings = settings
	d.mu.Unlock()
}

// validForQuery reports whether the node should be asked for its NodeInfo.
func (d *Discovery) validForQuery(key string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	last, ok := d.queried[key]
	return !ok || time.Since(last) > discoveryQueryCacheTTL
}

func (d *Discovery) markQueried(key string) {
	d.mu.Lock()
	d.queried[key] = time.Now().UTC()
	d.mu.Unlock()
}

func (d *Discovery) recordFrom(key, address, source string, info nodeInfo) {
	now := time.Now().UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	// Merge by address: the same node may be seen via the tree (keyed by public
	// key) and via a lobby response (keyed by address).
	for existingKey, inst := range d.instances {
		if inst.Address == address && existingKey != key {
			key = existingKey
			break
		}
	}
	if existing, ok := d.instances[key]; ok && existing.Address != "" {
		address = existing.Address
	}
	existing, ok := d.instances[key]
	if !ok {
		existing = DiscoveredInstance{PublicKey: key, FirstSeen: now}
	}
	existing.Address = address
	existing.SeenAt = now
	if info.Name != "" {
		existing.Name = info.Name
	}
	if info.PeerURI != "" {
		existing.PeerURI = info.PeerURI
	}
	existing.Jumper = info.Jumper
	existing.Connected = false
	if source != "" {
		existing.Source = source
	}
	d.instances[key] = existing
}

func (d *Discovery) markConnected(up map[string]bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, instance := range d.instances {
		instance.Connected = instance.PeerURI != "" && up[instance.PeerURI]
		d.instances[key] = instance
	}
}

func (d *Discovery) finish(err error, treeSize int, selfAddr string) {
	now := time.Now().UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastRun = now
	d.treeSize = treeSize
	if selfAddr != "" {
		d.selfAddr = selfAddr
	}
	if err != nil {
		d.lastError = err.Error()
	} else {
		d.lastError = ""
	}
	// Forget instances that stopped showing up.
	for key, instance := range d.instances {
		if now.Sub(instance.SeenAt) > discoveryInstanceTTL {
			delete(d.instances, key)
		}
	}
}

// Snapshot returns the instances sorted by name/address.
func (d *Discovery) Snapshot() ([]DiscoveredInstance, time.Time, string, int, string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]DiscoveredInstance, 0, len(d.instances))
	for _, instance := range d.instances {
		out = append(out, instance)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Connected != out[j].Connected {
			return out[i].Connected
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Address < out[j].Address
	})
	return out, d.lastRun, d.lastError, d.treeSize, d.selfAddr
}

// autoPeerURIs lists advertised peering URIs that are not configured yet.
func (d *Discovery) autoPeerURIs(current []string) []string {
	have := make(map[string]bool, len(current))
	for _, peer := range current {
		have[peer] = true
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := []string{}
	for _, instance := range d.instances {
		if instance.PeerURI == "" || have[instance.PeerURI] {
			continue
		}
		out = append(out, instance.PeerURI)
		if len(out) == discoveryMaxNewPeers {
			break
		}
	}
	sort.Strings(out)
	return out
}

// lobbyEntry is one instance as published by a lobby endpoint.
type lobbyEntry struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	PeerURI string `json:"peer_uri,omitempty"`
	Jumper  bool   `json:"jumper"`
	Port    int    `json:"port,omitempty"`
}

// ownNodeInfo reads the identity the launcher wrote into the router config.
func (a *App) ownNodeInfo() (name, peerURI string, jumper bool) {
	config, err := readYggdrasilConfig(a.configFile)
	if err != nil {
		return "", "", false
	}
	raw, ok := config["NodeInfo"].(map[string]any)
	if !ok {
		return "", "", false
	}
	if v, ok := raw["name"].(string); ok {
		name = v
	}
	if v, ok := raw["peer"].(string); ok {
		peerURI = v
	}
	jumper = infoFlag(raw["jumper"])
	return name, peerURI, jumper
}

// handleDiscoveryLobby publishes this instance plus every instance it knows, so
// one configured seed is enough for the rest of the network to be found.
func (a *App) handleDiscoveryLobby(w http.ResponseWriter, _ *http.Request) {
	settings := a.discovery.Settings()
	instances, _, _, _, selfAddr := a.discovery.Snapshot()
	out := make([]lobbyEntry, 0, len(instances)+1)
	if selfAddr != "" {
		name, peerURI, jumper := a.ownNodeInfo()
		out = append(out, lobbyEntry{Name: name, Address: selfAddr, PeerURI: peerURI, Jumper: jumper, Port: settings.LobbyPort})
	}
	for _, inst := range instances {
		if inst.Address == selfAddr {
			continue
		}
		out = append(out, lobbyEntry{Name: inst.Name, Address: inst.Address, PeerURI: inst.PeerURI, Jumper: inst.Jumper, Port: settings.LobbyPort})
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": out})
}

func (a *App) fetchLobby(ctx context.Context, addr string, port int) ([]lobbyEntry, error) {
	url := fmt.Sprintf("http://[%s]:%d/api/discovery/lobby", addr, port)
	reqCtx, cancel := context.WithTimeout(ctx, discoveryNodeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: discoveryNodeTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lobby %s 返回 %s", addr, resp.Status)
	}
	var env struct {
		Instances []lobbyEntry `json:"instances"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return nil, err
	}
	return env.Instances, nil
}

// gossip asks configured seeds and known instances what they know.
func (a *App) gossip(ctx context.Context, settings DiscoverySettings) {
	_, _, _, _, selfAddr := a.discovery.Snapshot()
	targets := map[string]bool{}
	for _, seed := range settings.Seeds {
		if seed != "" && seed != selfAddr {
			targets[seed] = true
		}
	}
	instances, _, _, _, _ := a.discovery.Snapshot()
	for _, inst := range instances {
		if inst.Address != "" && inst.Address != selfAddr {
			targets[inst.Address] = true
		}
	}
	port := settings.LobbyPort
	if port == 0 {
		port = defaultListenPortNumber
	}
	checked := 0
	for addr := range targets {
		if checked >= discoveryMaxLobbyTargets {
			break
		}
		checked++
		if ctx.Err() != nil {
			return
		}
		entries, err := a.fetchLobby(ctx, addr, port)
		if err != nil {
			// A seed being offline is normal; try again next cycle.
			continue
		}
		for _, entry := range entries {
			if entry.Address == "" || entry.Address == selfAddr {
				continue
			}
			a.discovery.recordFrom(entry.Address, entry.Address, "lobby", nodeInfo{
				IsInstance: true,
				Name:       entry.Name,
				PeerURI:    entry.PeerURI,
				Jumper:     entry.Jumper,
			})
		}
	}
}

// treeEntry is one row of the admin gettree command.
type treeEntry struct {
	Address string `json:"address"`
	Key     string `json:"key"`
}

func (a *App) queryTree(ctx context.Context) ([]treeEntry, error) {
	raw, err := runYggdrasilJSON(ctx, a.adminEndpoint, "gettree")
	if err != nil {
		return nil, err
	}
	var env struct {
		Tree []treeEntry `json:"tree"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode gettree: %w", err)
	}
	return env.Tree, nil
}

func (a *App) queryNodeInfo(ctx context.Context, key string) (nodeInfo, error) {
	reqCtx, cancel := context.WithTimeout(ctx, discoveryNodeTimeout)
	defer cancel()
	raw, err := runYggdrasilJSON(reqCtx, a.adminEndpoint, "getnodeinfo", "key="+key)
	if err != nil {
		return nodeInfo{}, err
	}
	// A node without NodeInfo answers with an empty object.
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return nodeInfo{}, nil
	}
	return parseNodeInfo(raw), nil
}

// runDiscoveryCycle asks the tree for known nodes, then queries the NodeInfo of
// the ones not asked recently, and keeps the instances that advertise us.
func (a *App) runDiscoveryCycle(ctx context.Context) {
	settings := a.discovery.Settings()
	if !settings.Enabled {
		return
	}

	self, err := a.node.querySelf(ctx)
	if err != nil {
		a.discovery.finish(fmt.Errorf("读取本节点信息失败：%w", err), 0, "")
		return
	}
	tree, err := a.queryTree(ctx)
	if err != nil {
		a.discovery.finish(fmt.Errorf("读取网络节点列表失败：%w", err), 0, self.Address)
		return
	}

	budget := settings.MaxNodesPerRun
	for _, entry := range tree {
		if budget <= 0 {
			break
		}
		if entry.Key == "" || entry.Address == self.Address {
			continue
		}
		if !a.discovery.validForQuery(entry.Key) {
			continue
		}
		budget--
		a.discovery.markQueried(entry.Key)
		info, err := a.queryNodeInfo(ctx, entry.Key)
		if err != nil || !info.IsInstance {
			continue
		}
		a.discovery.recordFrom(entry.Key, entry.Address, "tree", info)
		a.event("info", "discovery", "发现同类实例 %s（%s）", displayInstanceName(info, entry.Address), entry.Address)
	}

	a.gossip(ctx, settings)

	up, err := a.routerPeersUp(ctx)
	if err != nil {
		up = map[string]bool{}
	}
	a.discovery.markConnected(up)
	a.discovery.finish(nil, len(tree), self.Address)

	if !settings.AutoConnect {
		return
	}
	current, _ := readPeers(a.configFile)
	candidates := a.discovery.autoPeerURIs(current)
	if len(candidates) == 0 {
		return
	}
	applied, err := a.switchPeers(ctx, current, candidates)
	if err != nil {
		a.event("warn", "discovery", "自动直连未生效：%v", err)
		return
	}
	a.event("info", "discovery", "自动直连生效，当前 Peer %d 个", len(applied))
}

func displayInstanceName(info nodeInfo, address string) string {
	if info.Name != "" {
		return info.Name
	}
	return address
}

// watchDiscovery runs the discovery loop.
func (a *App) watchDiscovery(ctx context.Context) {
	// The admin socket only appears once the router is up; without this the
	// first cycle would always fail on a fresh start.
	if a.adminEndpoint != "" {
		waitForNodeSocket(ctx, a.adminEndpoint, nodeSocketWaitTimeout)
	}
	failures := 0
	for {
		settings := a.discovery.Settings()
		if settings.Enabled {
			a.runDiscoveryCycle(ctx)
			if _, _, lastErr, _, _ := a.discovery.Snapshot(); lastErr != "" {
				failures++
			} else {
				failures = 0
			}
		}
		interval := time.Duration(settings.IntervalMinutes) * time.Minute
		// Retry soon after an error, but do not hammer a broken setup.
		if failures > 0 && failures < 5 && interval > 30*time.Second {
			interval = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

type discoveryPayload struct {
	Settings    DiscoverySettings    `json:"settings"`
	Instances   []DiscoveredInstance `json:"instances"`
	LastRun     time.Time            `json:"last_run"`
	LastError   string               `json:"last_error,omitempty"`
	TreeSize    int                  `json:"tree_size"`
	SelfAddress string               `json:"self_address,omitempty"`
}

func (a *App) discoveryPayload() discoveryPayload {
	instances, lastRun, lastError, treeSize, selfAddr := a.discovery.Snapshot()
	return discoveryPayload{
		Settings:    a.discovery.Settings(),
		Instances:   instances,
		LastRun:     lastRun,
		LastError:   lastError,
		TreeSize:    treeSize,
		SelfAddress: selfAddr,
	}
}

func (a *App) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.discoveryPayload())
}

func (a *App) handleUpdateDiscovery(w http.ResponseWriter, r *http.Request) {
	var settings DiscoverySettings
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid discovery settings: %w", err))
		return
	}
	settings, err := normalizeDiscoverySettings(settings)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := a.writeDiscoverySettings(settings); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	a.discovery.ApplySettings(settings)
	a.event("info", "discovery", "发现设置已更新：enabled=%t auto_connect=%t", settings.Enabled, settings.AutoConnect)
	writeJSON(w, http.StatusOK, a.discoveryPayload())
}

// handleDiscoveryScan forces one cycle immediately.
func (a *App) handleDiscoveryScan(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	settings := a.discovery.Settings()
	if !settings.Enabled {
		writeError(w, http.StatusBadRequest, errors.New("发现功能当前是关闭的"))
		return
	}
	a.runDiscoveryCycle(ctx)
	writeJSON(w, http.StatusOK, a.discoveryPayload())
}

func (a *App) readDiscoverySettings() (DiscoverySettings, error) {
	settings := defaultDiscoverySettings()
	data, err := os.ReadFile(a.discoveryFile)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return settings, nil
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return settings, fmt.Errorf("decode discovery settings: %w", err)
	}
	return normalizeDiscoverySettings(settings)
}

func (a *App) writeDiscoverySettings(settings DiscoverySettings) error {
	settings, err := normalizeDiscoverySettings(settings)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.discoveryFile), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(a.discoveryFile, append(data, '\n'))
}
