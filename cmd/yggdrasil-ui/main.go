package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web/*
var webFiles embed.FS

type Rule struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	ListenPort int       `json:"listen_port"`
	TargetHost string    `json:"target_host"`
	TargetPort int       `json:"target_port"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type RuleStatus struct {
	Rule
	Running      bool       `json:"running"`
	Active       int        `json:"active"`
	Connections  int64      `json:"connections"`
	BytesIn      int64      `json:"bytes_in"`
	BytesOut     int64      `json:"bytes_out"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	LastActivity *time.Time `json:"last_activity,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
}

type PeerSettings struct {
	Peers           []string `json:"peers"`
	RestartNeeded   bool     `json:"restart_needed,omitempty"`
	ConfigAvailable bool     `json:"config_available"`
	HotReloaded     bool     `json:"hot_reloaded,omitempty"`
	HotReloadError  string   `json:"hot_reload_error,omitempty"`
}

type PublicPeer struct {
	Country      string  `json:"country"`
	Address      string  `json:"address"`
	Status       string  `json:"status"`
	Reliability  int     `json:"reliability"`
	LatencyMS    float64 `json:"latency_ms,omitempty"`
	LatencyError string  `json:"latency_error,omitempty"`
}

type PeerAutoSettings struct {
	Enabled         bool         `json:"enabled"`
	Countries       []string     `json:"countries"`
	Limit           int          `json:"limit"`
	IntervalMinutes int          `json:"interval_minutes"`
	TimeoutMS       int          `json:"timeout_ms"`
	LastRunAt       time.Time    `json:"last_run_at,omitempty"`
	LastError       string       `json:"last_error,omitempty"`
	LastSelected    []string     `json:"last_selected,omitempty"`
	LastMeasured    []PublicPeer `json:"last_measured,omitempty"`
}

type PeerMeasureRequest struct {
	Peers     []string `json:"peers"`
	TimeoutMS int      `json:"timeout_ms"`
}

type looseInt int

func (v *looseInt) UnmarshalJSON(data []byte) error {
	var number int
	if err := json.Unmarshal(data, &number); err == nil {
		*v = looseInt(number)
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	if text == "" {
		*v = 0
		return nil
	}
	parsed, err := strconv.Atoi(text)
	if err != nil {
		return err
	}
	*v = looseInt(parsed)
	return nil
}

type PeerCandidate struct {
	Address      string   `json:"address"`
	Source       string   `json:"source"`
	Country      string   `json:"country,omitempty"`
	Status       string   `json:"status,omitempty"`
	Reliability  looseInt `json:"reliability,omitempty"`
	Enabled      bool     `json:"enabled"`
	Latency      string   `json:"latency,omitempty"`
	LatencyMS    float64  `json:"latency_ms,omitempty"`
	LatencyError string   `json:"latency_error,omitempty"`
	Measured     bool     `json:"measured,omitempty"`
}

type Store struct {
	mu    sync.RWMutex
	path  string
	rules []Rule
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, rules: []Rule{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &s.rules); err != nil {
			return nil, fmt.Errorf("decode rules: %w", err)
		}
	}
	return s, nil
}

func (s *Store) List() []Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := append([]Rule(nil), s.rules...)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *Store) Save(rule Rule) (Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if rule.ID == "" {
		rule.ID = fmt.Sprintf("rule-%d", now.UnixNano())
		rule.CreatedAt = now
	}
	rule.UpdatedAt = now
	for i := range s.rules {
		if s.rules[i].ID == rule.ID {
			rule.CreatedAt = s.rules[i].CreatedAt
			s.rules[i] = rule
			return rule, s.persistLocked()
		}
	}
	s.rules = append(s.rules, rule)
	return rule, s.persistLocked()
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rules {
		if s.rules[i].ID == id {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			return s.persistLocked()
		}
	}
	return os.ErrNotExist
}

func (s *Store) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.rules, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

type counterWriter struct {
	io.Writer
	n  *atomic.Int64
	at *atomic.Int64
}

func (w counterWriter) Write(p []byte) (int, error) {
	if w.at != nil {
		w.at.Store(time.Now().UnixNano())
	}
	n, err := w.Writer.Write(p)
	w.n.Add(int64(n))
	return n, err
}

type counterReader struct {
	io.Reader
	n *atomic.Int64
}

func (r counterReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n.Add(int64(n))
	return n, err
}

type connRecord struct {
	Remote    string `json:"remote"`
	StartedAt int64  `json:"started_at"`
	EndedAt   int64  `json:"ended_at"`
	BytesIn   int64  `json:"bytes_in"`
	BytesOut  int64  `json:"bytes_out"`
}

type connRing struct {
	mu    sync.Mutex
	items []connRecord
	cap   int
}

func newConnRing(capacity int) *connRing { return &connRing{items: []connRecord{}, cap: capacity} }

func (r *connRing) add(record connRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, record)
	if len(r.items) > r.cap {
		r.items = r.items[len(r.items)-r.cap:]
	}
}

func (r *connRing) list() []connRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]connRecord(nil), r.items...)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

type forwarder struct {
	rule         Rule
	listener     net.Listener
	cancel       context.CancelFunc
	connections  atomic.Int64
	active       atomic.Int64
	bytesIn      atomic.Int64
	bytesOut     atomic.Int64
	startedAt    time.Time
	lastActivity atomic.Int64
	conns        *connRing
	lastError    atomic.Value
	done         chan struct{}
}

type Manager struct {
	mu         sync.RWMutex
	address    string
	forwarders map[string]*forwarder
}

func NewManager() *Manager { return &Manager{forwarders: make(map[string]*forwarder)} }

func (m *Manager) SetAddress(address string) {
	m.mu.Lock()
	m.address = strings.TrimSpace(address)
	m.mu.Unlock()
}

func (m *Manager) Start(rule Rule) error {
	if err := validateRule(rule); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.address == "" {
		return errors.New("Yggdrasil address is not ready")
	}
	if existing, ok := m.forwarders[rule.ID]; ok {
		select {
		case <-existing.done:
			delete(m.forwarders, rule.ID)
		default:
			return nil
		}
	}
	for _, existing := range m.forwarders {
		if existing.rule.ListenPort == rule.ListenPort {
			return fmt.Errorf("port %d is already used by %q", rule.ListenPort, existing.rule.Name)
		}
	}
	listener, err := net.Listen("tcp6", net.JoinHostPort(m.address, fmt.Sprint(rule.ListenPort)))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &forwarder{rule: rule, listener: listener, cancel: cancel, startedAt: time.Now().UTC(), conns: newConnRing(50), done: make(chan struct{})}
	f.lastError.Store("")
	m.forwarders[rule.ID] = f
	go m.serve(ctx, f)
	return nil
}

func (m *Manager) serve(ctx context.Context, f *forwarder) {
	defer close(f.done)
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				f.lastError.Store(err.Error())
				m.removeForwarder(f)
			}
			return
		}
		go proxyConnection(ctx, conn, f)
	}
}

func (m *Manager) removeForwarder(f *forwarder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if current, ok := m.forwarders[f.rule.ID]; ok && current == f {
		delete(m.forwarders, f.rule.ID)
	}
}

func (m *Manager) RunningIDs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.forwarders))
	for id := range m.forwarders {
		ids = append(ids, id)
	}
	return ids
}

func proxyConnection(ctx context.Context, inbound net.Conn, f *forwarder) {
	defer inbound.Close()
	f.connections.Add(1)
	f.active.Add(1)
	record := connRecord{Remote: inbound.RemoteAddr().String(), StartedAt: time.Now().Unix()}
	var connIn, connOut atomic.Int64
	defer func() {
		f.active.Add(-1)
		record.EndedAt = time.Now().Unix()
		record.BytesIn = connIn.Load()
		record.BytesOut = connOut.Load()
		if f.conns != nil {
			f.conns.add(record)
		}
	}()
	dialer := net.Dialer{Timeout: 10 * time.Second}
	outbound, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(f.rule.TargetHost, fmt.Sprint(f.rule.TargetPort)))
	if err != nil {
		f.lastError.Store(err.Error())
		return
	}
	defer outbound.Close()
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(counterWriter{Writer: outbound, n: &f.bytesIn, at: &f.lastActivity}, counterReader{Reader: inbound, n: &connIn})
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(counterWriter{Writer: inbound, n: &f.bytesOut, at: &f.lastActivity}, counterReader{Reader: outbound, n: &connOut})
		done <- struct{}{}
	}()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

func (m *Manager) Stop(id string) {
	m.mu.Lock()
	f, ok := m.forwarders[id]
	if ok {
		delete(m.forwarders, id)
	}
	m.mu.Unlock()
	if ok {
		f.cancel()
		_ = f.listener.Close()
	}
}

func (m *Manager) StopAll() {
	m.mu.RLock()
	ids := make([]string, 0, len(m.forwarders))
	for id := range m.forwarders {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	for _, id := range ids {
		m.Stop(id)
	}
}

func (m *Manager) Status(rule Rule) RuleStatus {
	status := RuleStatus{Rule: rule}
	m.mu.RLock()
	f := m.forwarders[rule.ID]
	m.mu.RUnlock()
	if f != nil {
		status.Running = true
		status.Active = int(f.active.Load())
		status.Connections = f.connections.Load()
		status.BytesIn = f.bytesIn.Load()
		status.BytesOut = f.bytesOut.Load()
		status.LastError, _ = f.lastError.Load().(string)
		status.StartedAt = &f.startedAt
		if last := f.lastActivity.Load(); last > 0 {
			t := time.Unix(0, last).UTC()
			status.LastActivity = &t
		}
	}
	return status
}

func (m *Manager) RecentConnections(id string) []connRecord {
	m.mu.RLock()
	f := m.forwarders[id]
	m.mu.RUnlock()
	if f == nil {
		return nil
	}
	return f.conns.list()
}

func (m *Manager) MetricsSnapshot() []RuleMetric {
	m.mu.RLock()
	out := make([]RuleMetric, 0, len(m.forwarders))
	for id, f := range m.forwarders {
		out = append(out, RuleMetric{
			Key:         id,
			Name:        f.rule.Name,
			BytesIn:     f.bytesIn.Load(),
			BytesOut:    f.bytesOut.Load(),
			Connections: f.connections.Load(),
			Active:      int(f.active.Load()),
		})
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func validateRule(rule Rule) error {
	if strings.TrimSpace(rule.Name) == "" {
		return errors.New("name is required")
	}
	if rule.ListenPort < 1 || rule.ListenPort > 65535 {
		return errors.New("listen_port must be between 1 and 65535")
	}
	if strings.TrimSpace(rule.TargetHost) == "" {
		return errors.New("target_host is required")
	}
	if rule.TargetPort < 1 || rule.TargetPort > 65535 {
		return errors.New("target_port must be between 1 and 65535")
	}
	if rule.TargetHost == "127.0.0.1" || rule.TargetHost == "::1" || strings.EqualFold(rule.TargetHost, "localhost") {
		return errors.New("loopback targets are blocked to protect the management API")
	}
	return nil
}

type App struct {
	ctx                context.Context
	store              *Store
	manager            *Manager
	jumper             *JumperManager
	jumperSettingsFile string
	netdev             *NetCollector
	discovery          *Discovery
	discoveryFile      string
	addressFile        string
	statusFile         string
	configFile         string
	adminEndpoint      string
	autoConfigFile     string
	peerFile           string
	metrics            *MetricsStore
	events             *EventLog
	node               *NodeCollector
	autoMu             sync.Mutex
	autoRunnerMu       sync.Mutex
	autoCancel         context.CancelFunc
}

func (a *App) event(level, category, format string, args ...any) {
	if a.events != nil {
		a.events.Appendf(level, category, format, args...)
	}
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/peers", a.handleGetPeers)
	mux.HandleFunc("PUT /api/peers", a.handleUpdatePeers)
	mux.HandleFunc("POST /api/peers/measure", a.handleMeasurePeers)
	mux.HandleFunc("GET /api/peers/active-latency", a.handleActivePeerLatency)
	mux.HandleFunc("GET /api/peer-candidates", a.handleGetPeerCandidates)
	mux.HandleFunc("PUT /api/peer-candidates", a.handleUpdatePeerCandidates)
	mux.HandleFunc("GET /api/public-peers", a.handlePublicPeers)
	mux.HandleFunc("POST /api/peers/auto-select", a.handleAutoSelectPeers)
	mux.HandleFunc("GET /api/peers/auto-settings", a.handleGetAutoSettings)
	mux.HandleFunc("PUT /api/peers/auto-settings", a.handleUpdateAutoSettings)
	mux.HandleFunc("GET /api/rules", a.handleRules)
	mux.HandleFunc("POST /api/rules", a.handleCreateRule)
	mux.HandleFunc("PUT /api/rules/{id}", a.handleUpdateRule)
	mux.HandleFunc("DELETE /api/rules/{id}", a.handleDeleteRule)
	mux.HandleFunc("POST /api/rules/{id}/start", a.handleStartRule)
	mux.HandleFunc("POST /api/rules/{id}/stop", a.handleStopRule)
	mux.HandleFunc("GET /api/rules/{id}/connections", a.handleRuleConnections)
	mux.HandleFunc("POST /api/test-target", a.handleTestTarget)
	mux.HandleFunc("GET /api/jumper", a.handleJumper)
	mux.HandleFunc("PUT /api/jumper", a.handleUpdateJumper)
	mux.HandleFunc("POST /api/jumper/start", a.handleStartJumper)
	mux.HandleFunc("POST /api/jumper/stop", a.handleStopJumper)
	mux.HandleFunc("POST /api/jumper/logs/clear", a.handleClearJumperLogs)
	mux.HandleFunc("GET /api/overview", a.handleOverview)
	mux.HandleFunc("GET /api/node", a.handleNode)
	mux.HandleFunc("GET /api/interfaces", a.handleInterfaces)
	mux.HandleFunc("GET /api/discovery", a.handleDiscovery)
	mux.HandleFunc("PUT /api/discovery", a.handleUpdateDiscovery)
	mux.HandleFunc("POST /api/discovery/scan", a.handleDiscoveryScan)
	mux.HandleFunc("GET /api/discovery/lobby", a.handleDiscoveryLobby)
	mux.HandleFunc("GET /api/metrics/series", a.handleMetricsSeries)
	mux.HandleFunc("GET /api/events", a.handleEvents)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	static, _ := fs.Sub(webFiles, "web")
	mux.Handle("/", http.FileServer(http.FS(static)))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func (a *App) handleStatus(w http.ResponseWriter, _ *http.Request) {
	address := readTrimmed(a.addressFile)
	writeJSON(w, http.StatusOK, map[string]any{"address": address, "ready": address != "", "network_status": readTrimmed(a.statusFile)})
}

func (a *App) handleGetPeers(w http.ResponseWriter, _ *http.Request) {
	peers, err := readPeers(a.configFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, PeerSettings{Peers: []string{}, ConfigAvailable: false})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, PeerSettings{Peers: peers, ConfigAvailable: true})
}

func (a *App) handleUpdatePeers(w http.ResponseWriter, r *http.Request) {
	var input PeerSettings
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	peers, err := normalizePeers(input.Peers)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	oldPeers, _ := readPeers(a.configFile)
	applied, err := a.switchPeers(r.Context(), oldPeers, peers)
	if err != nil {
		// The previous list is still in effect: report it and say why.
		a.event("warn", "peers", "应用中继列表失败：%v", err)
		writeJSON(w, http.StatusOK, PeerSettings{
			Peers:           applied,
			ConfigAvailable: true,
			RestartNeeded:   true,
			HotReloadError:  err.Error(),
		})
		return
	}
	a.event("info", "peers", "保存并热加载 %d 个中继节点", len(applied))
	writeJSON(w, http.StatusOK, PeerSettings{Peers: applied, ConfigAvailable: true, HotReloaded: true})
}

func (a *App) handleMeasurePeers(w http.ResponseWriter, r *http.Request) {
	var input PeerMeasureRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	peers, err := normalizePeers(input.Peers)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(peers) > 1000 {
		writeError(w, http.StatusBadRequest, errors.New("at most 1000 peers can be measured at once"))
		return
	}
	timeout := time.Duration(input.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	if timeout < 250*time.Millisecond || timeout > 5*time.Second {
		writeError(w, http.StatusBadRequest, errors.New("timeout_ms must be between 250 and 5000"))
		return
	}
	targets := make([]PublicPeer, 0, len(peers))
	for _, peer := range peers {
		targets = append(targets, PublicPeer{Address: peer})
	}
	measured := measurePeerLatencies(r.Context(), targets, timeout)
	sortMeasuredPeers(measured)
	a.event("info", "peers", "测速完成 %d 个中继节点", len(measured))
	writeJSON(w, http.StatusOK, measured)
}

func (a *App) handleActivePeerLatency(w http.ResponseWriter, r *http.Request) {
	peers, err := readPeers(a.configFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, map[string]any{"count": 0})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(peers) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"count": 0})
		return
	}
	targets := make([]PublicPeer, 0, len(peers))
	for _, peer := range peers {
		targets = append(targets, PublicPeer{Address: peer})
	}
	measured := measurePeerLatencies(r.Context(), targets, 1500*time.Millisecond)
	var count int
	var total float64
	for _, peer := range measured {
		if peer.LatencyError != "" {
			continue
		}
		count++
		total += peer.LatencyMS
	}
	if count == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"count": 0, "measured": measured})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": count, "avg_latency_ms": total / float64(count), "measured": measured})
}

func (a *App) handleGetPeerCandidates(w http.ResponseWriter, _ *http.Request) {
	candidates, err := readPeerCandidates(a.peerFile)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, candidates)
}

func (a *App) handleUpdatePeerCandidates(w http.ResponseWriter, r *http.Request) {
	var candidates []PeerCandidate
	dec := json.NewDecoder(io.LimitReader(r.Body, 512<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&candidates); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	candidates, err := normalizePeerCandidates(candidates)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := writePeerCandidates(a.peerFile, candidates); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, candidates)
}

func (a *App) handlePublicPeers(w http.ResponseWriter, r *http.Request) {
	peers, err := fetchPublicPeers(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	countries := splitCountries(r.URL.Query().Get("countries"))
	peers = filterPeersByCountries(peers, countries)
	a.event("info", "peers", "从 publicpeers 拉取到 %d 个在线节点", len(peers))
	writeJSON(w, http.StatusOK, peers)
}

func (a *App) handleAutoSelectPeers(w http.ResponseWriter, r *http.Request) {
	settings, err := a.decodeAutoSettings(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	result, err := a.runAutoPeerSelection(r.Context(), settings, true)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	a.restartAutoPeers(result)
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleGetAutoSettings(w http.ResponseWriter, _ *http.Request) {
	settings, err := a.readAutoSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a *App) handleUpdateAutoSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := a.decodeAutoSettings(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := a.writeAutoSettings(settings); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	a.restartAutoPeers(settings)
	if settings.Enabled {
		a.event("info", "auto", "开启自动中继选择（国家 %v，上限 %d，每 %d 分钟）", settings.Countries, settings.Limit, settings.IntervalMinutes)
	} else {
		a.event("info", "auto", "关闭自动中继选择")
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a *App) handleRules(w http.ResponseWriter, _ *http.Request) {
	rules := a.store.List()
	out := make([]RuleStatus, 0, len(rules))
	for _, rule := range rules {
		out = append(out, a.manager.Status(rule))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleOverview(w http.ResponseWriter, _ *http.Request) {
	address := readTrimmed(a.addressFile)
	rules := a.store.List()
	out := make([]RuleStatus, 0, len(rules))
	for _, rule := range rules {
		out = append(out, a.manager.Status(rule))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": map[string]any{"address": address, "ready": address != "", "network_status": readTrimmed(a.statusFile)},
		"node":   a.node.Snapshot(),
		"rules":  out,
	})
}

// metricsSnapshot 汇总发布规则的累计计数器，
// 供采样器写入同一条时间线（__all__ 因此代表全部转发流量）。
func (a *App) metricsSnapshot() []RuleMetric {
	return a.manager.MetricsSnapshot()
}

func (a *App) handleNode(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.node.Snapshot())
}

func (a *App) handleMetricsSeries(w http.ResponseWriter, r *http.Request) {
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "day"
	}
	var keys []string
	for _, field := range strings.Split(r.URL.Query().Get("rules"), ",") {
		if key := strings.TrimSpace(field); key != "" {
			keys = append(keys, key)
		}
	}
	interval, series := a.metrics.Query(window, keys)
	if interval == 0 {
		writeError(w, http.StatusBadRequest, errors.New("unknown window"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"window": window, "interval_s": interval, "series": series})
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	limit := 60
	if value := r.URL.Query().Get("limit"); value != "" {
		if n, err := strconv.Atoi(value); err == nil && n > 0 {
			limit = n
		}
	}
	writeJSON(w, http.StatusOK, a.events.List(limit))
}

func (a *App) handleRuleConnections(w http.ResponseWriter, r *http.Request) {
	rule, ok := a.findRule(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, os.ErrNotExist)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule": rule.Name, "connections": a.manager.RecentConnections(rule.ID)})
}

func decodeRule(r *http.Request) (Rule, error) {
	var rule Rule
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rule); err != nil {
		return rule, err
	}
	rule.Name = strings.TrimSpace(rule.Name)
	rule.TargetHost = strings.TrimSpace(rule.TargetHost)
	return rule, validateRule(rule)
}

func (a *App) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	rule, err := decodeRule(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rule.ID = ""
	saved, err := a.store.Save(rule)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if saved.Enabled {
		if err := a.manager.Start(saved); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
	}
	a.event("info", "rule", "创建发布规则 %q（监听 :%d → %s:%d）", saved.Name, saved.ListenPort, saved.TargetHost, saved.TargetPort)
	writeJSON(w, http.StatusCreated, a.manager.Status(saved))
}

func (a *App) findRule(id string) (Rule, bool) {
	for _, rule := range a.store.List() {
		if rule.ID == id {
			return rule, true
		}
	}
	return Rule{}, false
}

func (a *App) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	old, ok := a.findRule(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, os.ErrNotExist)
		return
	}
	rule, err := decodeRule(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rule.ID, rule.CreatedAt = old.ID, old.CreatedAt
	a.manager.Stop(rule.ID)
	saved, err := a.store.Save(rule)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if saved.Enabled {
		if err := a.manager.Start(saved); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
	}
	a.event("info", "rule", "更新发布规则 %q", saved.Name)
	writeJSON(w, http.StatusOK, a.manager.Status(saved))
}

func (a *App) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rule, found := a.findRule(id)
	a.manager.Stop(id)
	if err := a.store.Delete(id); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	a.metrics.Remove(id)
	if found {
		a.event("info", "rule", "删除发布规则 %q", rule.Name)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleStartRule(w http.ResponseWriter, r *http.Request) {
	rule, ok := a.findRule(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, os.ErrNotExist)
		return
	}
	rule.Enabled = true
	saved, err := a.store.Save(rule)
	if err == nil {
		err = a.manager.Start(saved)
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	a.event("info", "rule", "启动发布规则 %q", saved.Name)
	writeJSON(w, http.StatusOK, a.manager.Status(saved))
}

func (a *App) handleStopRule(w http.ResponseWriter, r *http.Request) {
	rule, ok := a.findRule(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, os.ErrNotExist)
		return
	}
	a.manager.Stop(rule.ID)
	rule.Enabled = false
	saved, err := a.store.Save(rule)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	a.event("info", "rule", "停止发布规则 %q", saved.Name)
	writeJSON(w, http.StatusOK, a.manager.Status(saved))
}

func (a *App) handleTestTarget(w http.ResponseWriter, r *http.Request) {
	rule, err := decodeRule(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	latency, err := testTCP(rule.TargetHost, rule.TargetPort, 5*time.Second)
	if err != nil {
		a.event("warn", "rule", "目标连通性测试失败 %s:%d：%v", rule.TargetHost, rule.TargetPort, err)
		writeError(w, http.StatusBadGateway, err)
		return
	}
	a.event("info", "rule", "目标连通性测试成功 %s:%d，耗时 %.1f ms", rule.TargetHost, rule.TargetPort, latency)
	writeJSON(w, http.StatusOK, map[string]any{"reachable": true, "latency_ms": latency})
}

func testTCP(host string, port int, timeout time.Duration) (float64, error) {
	started := time.Now()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), timeout)
	if err != nil {
		return 0, err
	}
	_ = conn.Close()
	return durationMS(time.Since(started)), nil
}

func testTCPMulti(host string, port int, timeout time.Duration, samples int) (float64, float64, error) {
	if samples <= 0 {
		samples = 1
	}
	var total float64
	var min float64
	for i := 0; i < samples; i++ {
		latency, err := testTCP(host, port, timeout)
		if err != nil {
			return 0, 0, err
		}
		total += latency
		if i == 0 || latency < min {
			min = latency
		}
	}
	return total / float64(samples), min, nil
}

func durationMS(duration time.Duration) float64 {
	return float64(duration.Microseconds()) / 1000
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func fetchPublicPeers(ctx context.Context) ([]PublicPeer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://publicpeers.neilalexander.dev/", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("public peers returned %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	return parsePublicPeersHTML(string(data)), nil
}

var (
	countryRe = regexp.MustCompile(`<th id=['"]country['"]>([^<]+)</th>`)
	peerRe    = regexp.MustCompile(`(?s)<tr class=['"]([^'"]+)['"]>\s*<td id=['"]address['"]>([^<]+)</td>\s*<td id=['"]status['"]>([^<]+)</td>\s*<td id=['"]reliability['"]>([0-9]+)%</td>`)
)

func parsePublicPeersHTML(page string) []PublicPeer {
	matches := regexp.MustCompile(`(?s)<th id=['"]country['"]>[^<]+</th>|<tr class=['"][^'"]+['"]>\s*<td id=['"]address['"]>[^<]+</td>\s*<td id=['"]status['"]>[^<]+</td>\s*<td id=['"]reliability['"]>[0-9]+%</td>`).FindAllString(page, -1)
	country := ""
	peers := []PublicPeer{}
	for _, match := range matches {
		if parts := countryRe.FindStringSubmatch(match); len(parts) == 2 {
			country = strings.TrimSpace(html.UnescapeString(parts[1]))
			continue
		}
		parts := peerRe.FindStringSubmatch(match)
		if len(parts) != 5 || !strings.Contains(parts[1], "statusgood") {
			continue
		}
		reliability, _ := strconv.Atoi(parts[4])
		peers = append(peers, PublicPeer{
			Country:     country,
			Address:     strings.TrimSpace(html.UnescapeString(parts[2])),
			Status:      strings.TrimSpace(html.UnescapeString(parts[3])),
			Reliability: reliability,
		})
	}
	return peers
}

func splitCountries(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
	countries := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field != "" {
			countries = append(countries, field)
		}
	}
	return countries
}

func filterPeersByCountries(peers []PublicPeer, countries []string) []PublicPeer {
	if len(countries) == 0 {
		return peers
	}
	allowed := map[string]bool{}
	for _, country := range countries {
		country = strings.ToLower(strings.TrimSpace(country))
		if country != "" {
			allowed[country] = true
		}
	}
	if len(allowed) == 0 {
		return peers
	}
	filtered := make([]PublicPeer, 0, len(peers))
	for _, peer := range peers {
		if allowed[strings.ToLower(peer.Country)] {
			filtered = append(filtered, peer)
		}
	}
	return filtered
}

func measurePeerLatencies(ctx context.Context, peers []PublicPeer, timeout time.Duration) []PublicPeer {
	measured := make([]PublicPeer, len(peers))
	copy(measured, peers)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i := range measured {
		peer := &measured[i]
		if !isTCPPeer(peer.Address) {
			peer.LatencyError = "protocol is not TCP measurable"
			continue
		}
		hostPort, err := peerHostPort(peer.Address)
		if err != nil {
			peer.LatencyError = err.Error()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(p *PublicPeer, hp string) {
			defer wg.Done()
			defer func() { <-sem }()
			started := time.Now()
			dialer := net.Dialer{Timeout: timeout}
			conn, err := dialer.DialContext(ctx, "tcp", hp)
			if err != nil {
				p.LatencyError = err.Error()
			} else {
				p.LatencyMS = durationMS(time.Since(started))
				_ = conn.Close()
			}
		}(peer, hostPort)
	}
	wg.Wait()
	return measured
}

func sortMeasuredPeers(peers []PublicPeer) {
	sort.SliceStable(peers, func(i, j int) bool {
		if peers[i].LatencyError == "" && peers[j].LatencyError != "" {
			return true
		}
		if peers[i].LatencyError != "" && peers[j].LatencyError == "" {
			return false
		}
		if peers[i].LatencyMS == peers[j].LatencyMS {
			return peers[i].Reliability > peers[j].Reliability
		}
		return peers[i].LatencyMS < peers[j].LatencyMS
	})
}

func isTCPPeer(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "tcp", "tls", "ws", "wss":
		return true
	default:
		return false
	}
}

func peerHostPort(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	if u.Host == "" {
		return "", fmt.Errorf("peer %q has no host", address)
	}
	if u.Port() == "" {
		return "", fmt.Errorf("peer %q has no port", address)
	}
	return u.Host, nil
}

func defaultAutoSettings() PeerAutoSettings {
	return PeerAutoSettings{Enabled: true, Countries: []string{}, Limit: 2, IntervalMinutes: 360, TimeoutMS: 1500}
}

func normalizeAutoSettings(settings PeerAutoSettings) (PeerAutoSettings, error) {
	if settings.Limit <= 0 {
		settings.Limit = 2
	}
	if settings.Limit > 4 {
		settings.Limit = 4
	}
	if settings.IntervalMinutes == 0 {
		settings.IntervalMinutes = 360
	}
	if settings.IntervalMinutes < 10 {
		return settings, errors.New("interval_minutes must be at least 10")
	}
	if settings.TimeoutMS == 0 {
		settings.TimeoutMS = 1500
	}
	if settings.TimeoutMS < 250 || settings.TimeoutMS > 5000 {
		return settings, errors.New("timeout_ms must be between 250 and 5000")
	}
	settings.Countries = splitCountries(strings.Join(settings.Countries, "\n"))
	return settings, nil
}

func (a *App) decodeAutoSettings(r *http.Request) (PeerAutoSettings, error) {
	settings := defaultAutoSettings()
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		return settings, err
	}
	return normalizeAutoSettings(settings)
}

func (a *App) readAutoSettings() (PeerAutoSettings, error) {
	settings := defaultAutoSettings()
	data, err := os.ReadFile(a.autoConfigFile)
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
		return settings, fmt.Errorf("decode auto peer settings: %w", err)
	}
	return normalizeAutoSettings(settings)
}

func (a *App) writeAutoSettings(settings PeerAutoSettings) error {
	settings, err := normalizeAutoSettings(settings)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.autoConfigFile), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.autoConfigFile + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, a.autoConfigFile)
}

func (a *App) runAutoPeerSelection(ctx context.Context, settings PeerAutoSettings, saveSettings bool) (PeerAutoSettings, error) {
	settings, err := normalizeAutoSettings(settings)
	if err != nil {
		return settings, err
	}
	a.autoMu.Lock()
	defer a.autoMu.Unlock()
	peers, err := fetchPublicPeers(ctx)
	if err != nil {
		settings.LastError = err.Error()
		settings.LastRunAt = time.Now().UTC()
		if saveSettings {
			_ = a.writeAutoSettings(settings)
		}
		a.event("warn", "auto", "自动中继选择失败：%v", err)
		return settings, err
	}
	peers = filterPeersByCountries(peers, settings.Countries)
	measured := measurePeerLatencies(ctx, peers, time.Duration(settings.TimeoutMS)*time.Millisecond)
	sortMeasuredPeers(measured)
	selected := make([]string, 0, settings.Limit)
	for _, peer := range measured {
		if peer.LatencyError != "" {
			continue
		}
		selected = append(selected, peer.Address)
		if len(selected) == settings.Limit {
			break
		}
	}
	settings.LastRunAt = time.Now().UTC()
	settings.LastMeasured = measured
	settings.LastSelected = selected
	oldPeers, _ := readPeers(a.configFile)
	if len(selected) == 0 {
		settings.LastError = "no reachable public peers found"
		if saveSettings {
			_ = a.writeAutoSettings(settings)
		}
		a.event("warn", "auto", "自动中继选择失败：没有可达的公共节点")
		return settings, errors.New(settings.LastError)
	}
	if best := minMeasuredLatency(measured); best < peerImplausibleLatencyMS {
		// Typical of a host behind a local transparent proxy: every TCP connect
		// is answered instantly, so the ranking carries no information.
		a.event("warn", "auto", "测速最低仅 %.2f ms，疑似被本地透明代理劫持，延迟排序不可信；本次以实际建链结果为准", best)
	}
	applied, err := a.switchPeers(ctx, oldPeers, selected)
	if err != nil {
		settings.LastError = err.Error()
		if saveSettings {
			_ = a.writeAutoSettings(settings)
		}
		a.event("warn", "auto", "自动中继选择未生效：%v", err)
		return settings, err
	}
	settings.LastSelected = applied
	settings.LastError = ""
	if saveSettings {
		if err := a.writeAutoSettings(settings); err != nil {
			return settings, err
		}
	}
	a.event("info", "auto", "自动中继选择完成，生效 %d 个节点", len(applied))
	return settings, nil
}

func readPeers(path string) ([]string, error) {
	config, err := readYggdrasilConfig(path)
	if err != nil {
		return nil, err
	}
	raw, ok := config["Peers"].([]any)
	if !ok {
		return []string{}, nil
	}
	peers := make([]string, 0, len(raw))
	for _, value := range raw {
		peer, ok := value.(string)
		if ok && strings.TrimSpace(peer) != "" {
			peers = append(peers, peer)
		}
	}
	return peers, nil
}

func writePeers(path string, peers []string) error {
	config, err := readYggdrasilConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("Yggdrasil config is not ready yet")
	}
	if err != nil {
		return err
	}
	config["Peers"] = peers
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readYggdrasilConfig(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("decode yggdrasil config: %w", err)
	}
	return config, nil
}

func normalizePeers(input []string) ([]string, error) {
	seen := map[string]bool{}
	peers := make([]string, 0, len(input))
	for _, value := range input {
		peer := strings.TrimSpace(value)
		if peer == "" {
			continue
		}
		if strings.ContainsAny(peer, " \t\r\n") {
			return nil, fmt.Errorf("peer %q must not contain whitespace", peer)
		}
		if seen[peer] {
			continue
		}
		seen[peer] = true
		peers = append(peers, peer)
	}
	if len(peers) == 0 {
		return nil, errors.New("at least one peer is required")
	}
	return peers, nil
}

func readPeerCandidates(path string) ([]PeerCandidate, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []PeerCandidate{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return []PeerCandidate{}, nil
	}
	var candidates []PeerCandidate
	if err := json.Unmarshal(data, &candidates); err != nil {
		return nil, fmt.Errorf("decode peer candidates: %w", err)
	}
	return normalizePeerCandidates(candidates)
}

func writePeerCandidates(path string, candidates []PeerCandidate) error {
	candidates, err := normalizePeerCandidates(candidates)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(candidates, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func normalizePeerCandidates(input []PeerCandidate) ([]PeerCandidate, error) {
	seen := map[string]bool{}
	out := make([]PeerCandidate, 0, len(input))
	for _, candidate := range input {
		candidate.Address = strings.TrimSpace(candidate.Address)
		if candidate.Address == "" {
			continue
		}
		if strings.ContainsAny(candidate.Address, " \t\r\n") {
			return nil, fmt.Errorf("peer %q must not contain whitespace", candidate.Address)
		}
		if seen[candidate.Address] {
			continue
		}
		seen[candidate.Address] = true
		if strings.TrimSpace(candidate.Source) == "" {
			candidate.Source = "自定义"
		}
		out = append(out, candidate)
	}
	return out, nil
}

func (a *App) hotReloadPeers(oldPeers, newPeers []string) error {
	if a.adminEndpoint == "" {
		return errors.New("Yggdrasil admin endpoint is not configured")
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	oldSet := map[string]bool{}
	newSet := map[string]bool{}
	for _, peer := range oldPeers {
		oldSet[peer] = true
	}
	for _, peer := range newPeers {
		newSet[peer] = true
	}
	var failures []string
	for _, peer := range oldPeers {
		if !newSet[peer] {
			if err := runYggdrasilctl(ctx, a.adminEndpoint, "removePeer", "uri="+peer); err != nil {
				if !isPeerNotConfiguredError(err) {
					failures = append(failures, fmt.Sprintf("remove %s: %v", peer, err))
				}
			}
		}
	}
	for _, peer := range newPeers {
		if !oldSet[peer] {
			if err := runYggdrasilctl(ctx, a.adminEndpoint, "addPeer", "uri="+peer); err != nil {
				failures = append(failures, fmt.Sprintf("add %s: %v", peer, err))
			}
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

func isPeerNotConfiguredError(err error) bool {
	return strings.Contains(err.Error(), "peer is not configured")
}

func runYggdrasilctl(ctx context.Context, endpoint string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmdArgs := append([]string{"-endpoint=" + endpoint}, args...)
	cmd := exec.CommandContext(ctx, "yggdrasilctl", cmdArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func readTrimmed(path string) string {
	data, _ := os.ReadFile(path)
	return strings.TrimSpace(string(data))
}

func watchAddress(ctx context.Context, a *App) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	address := ""
	lastErrors := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			current := readTrimmed(a.addressFile)
			if current == "" {
				continue
			}
			if current != address {
				address = current
				a.manager.SetAddress(address)
				a.manager.StopAll()
				a.event("info", "node", "节点 IPv6 地址已就绪：%s", address)
			}
			enabled := map[string]bool{}
			for _, rule := range a.store.List() {
				if !rule.Enabled {
					continue
				}
				enabled[rule.ID] = true
				if err := a.manager.Start(rule); err != nil {
					if lastErrors[rule.ID] != err.Error() {
						log.Printf("start rule %s: %v", rule.ID, err)
						a.event("warn", "rule", "自动启动规则 %q 失败：%v", rule.Name, err)
						lastErrors[rule.ID] = err.Error()
					}
					continue
				}
				delete(lastErrors, rule.ID)
			}
			for _, id := range a.manager.RunningIDs() {
				if !enabled[id] {
					a.manager.Stop(id)
				}
			}
		}
	}
}

func watchNode(ctx context.Context, a *App) {
	waitForNodeSocket(ctx, a.adminEndpoint, nodeSocketWaitTimeout)
	ticker := time.NewTicker(nodePollInterval)
	defer ticker.Stop()
	a.node.Poll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.node.Poll(ctx)
		}
	}
}

func watchAutoPeers(ctx context.Context, a *App) {
	for {
		settings, err := a.readAutoSettings()
		if err != nil {
			log.Printf("read auto peer settings: %v", err)
			return
		}
		if !settings.Enabled {
			return
		}
		if _, err := a.runAutoPeerSelection(ctx, settings, true); err != nil {
			log.Printf("auto peer selection: %v", err)
		}
		timer := time.NewTimer(time.Duration(settings.IntervalMinutes) * time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a *App) restartAutoPeers(settings PeerAutoSettings) {
	a.autoRunnerMu.Lock()
	if a.autoCancel != nil {
		a.autoCancel()
		a.autoCancel = nil
	}
	if settings.Enabled && a.ctx != nil {
		ctx, cancel := context.WithCancel(a.ctx)
		a.autoCancel = cancel
		go watchAutoPeers(ctx, a)
	}
	a.autoRunnerMu.Unlock()
}

func startYggdrasil(ctx context.Context, script string) (*exec.Cmd, error) {
	if script == "" {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, script)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func main() {
	listen := flag.String("listen", env("LISTEN_ADDR", ":"+defaultListenPort), "management HTTP listen address")
	dataDir := flag.String("data-dir", env("DATA_DIR", "/var/lib/yggdrasil-ui"), "persistent data directory")
	runDir := flag.String("run-dir", env("RUN_DIR", "/run/yggdrasil"), "Yggdrasil runtime directory")
	yggDataDir := flag.String("yggdrasil-data-dir", env("YGGDRASIL_DATA_DIR", "/var/lib/yggdrasil"), "Yggdrasil persistent data directory")
	yggScript := flag.String("yggdrasil-script", env("YGGDRASIL_SCRIPT", "/usr/local/bin/start-yggdrasil"), "Yggdrasil launcher; empty disables it")
	jumperBinary := flag.String("jumper-binary", env("JUMPER_BINARY", "/usr/local/bin/yggdrasil-jumper"), "yggdrasil-jumper executable used for direct connection acceleration")
	healthcheck := flag.Bool("healthcheck", false, "check the local management server")
	flag.Parse()
	if *healthcheck {
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + healthcheckHostPort(*listen) + "/healthz")
		if err != nil {
			log.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			log.Fatalf("unexpected status: %s", resp.Status)
		}
		return
	}
	store, err := OpenStore(filepath.Join(*dataDir, "rules.json"))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := os.MkdirAll(*runDir, 0755); err != nil {
		log.Fatal(err)
	}
	cmd, err := startYggdrasil(ctx, *yggScript)
	if err != nil {
		log.Fatal(err)
	}
	metrics, err := OpenMetrics(filepath.Join(*dataDir, "metrics.json"))
	if err != nil {
		log.Fatal(err)
	}
	events, err := OpenEventLog(filepath.Join(*dataDir, "events.json"))
	if err != nil {
		log.Fatal(err)
	}
	app := &App{
		ctx:                ctx,
		store:              store,
		manager:            NewManager(),
		jumper:             NewJumperManager(*jumperBinary, filepath.Join(*dataDir, "jumper.conf")),
		jumperSettingsFile: filepath.Join(*dataDir, "jumper.json"),
		netdev:             NewNetCollector(netDevPath),
		discovery:          NewDiscovery(defaultDiscoverySettings()),
		discoveryFile:      filepath.Join(*dataDir, "discovery.json"),
		addressFile:        filepath.Join(*runDir, "address.txt"),
		statusFile:         filepath.Join(*runDir, "status"),
		configFile:         filepath.Join(*yggDataDir, "yggdrasil.conf"),
		adminEndpoint:      "unix://" + filepath.Join(*runDir, "admin.sock"),
		autoConfigFile:     filepath.Join(*dataDir, "peer-auto.json"),
		peerFile:           filepath.Join(*dataDir, "peer-candidates.json"),
		metrics:            metrics,
		events:             events,
		node:               NewNodeCollector("unix://" + filepath.Join(*runDir, "admin.sock")),
	}
	app.node.SetOnError(func(message string) {
		app.event("warn", "node", "节点信息读取失败：%s", message)
	})
	if discoverySettings, err := app.readDiscoverySettings(); err == nil {
		app.discovery.ApplySettings(discoverySettings)
	} else {
		log.Printf("read discovery settings: %v", err)
	}
	app.jumper.SetEventSink(app.event)
	app.startJumperFromSettings()
	sampler := &MetricsSampler{store: metrics, rules: app.metricsSnapshot, node: app.node.NodeCumulative}
	go sampler.Run(ctx)
	go watchNode(ctx, app)
	go app.netdev.Watch(ctx)
	go app.watchDiscovery(ctx)
	go watchAddress(ctx, app)
	if settings, err := app.readAutoSettings(); err == nil {
		app.restartAutoPeers(settings)
	} else {
		log.Printf("read auto peer settings: %v", err)
	}
	server := &http.Server{Addr: *listen, Handler: app.routes(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		app.manager.StopAll()
		app.jumper.Stop()
		app.metrics.Close()
		app.events.Close()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("management server listening on %s", *listen)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	if cmd != nil {
		_ = cmd.Wait()
	}
}

// defaultListenPort avoids 8080, which other apps on a LazyCat host (sharing
// the host network namespace) commonly occupy. The LPK manifest upstream must
// use the same port.
const defaultListenPort = "38080"

// defaultListenPortNumber is the numeric form used by discovery lobby URLs.
const defaultListenPortNumber = 38080

// healthcheckHostPort turns a listen address into a locally dialable one, so
// the healthcheck keeps working when the management port changes.
func healthcheckHostPort(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return net.JoinHostPort("127.0.0.1", defaultListenPort)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
