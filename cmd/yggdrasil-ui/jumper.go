package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	jumperLogCapacity     = 400
	jumperLogLines        = 200
	jumperRestartDelay    = 5 * time.Second
	jumperMaxRestartDelay = 60 * time.Second
	jumperScanBuffer      = 256 * 1024
	jumperStopTimeout     = 5 * time.Second
	jumperStartTimeout    = 3 * time.Second

	// A process that dies this quickly never reached a working state, so it
	// counts towards the circuit breaker below instead of a normal restart.
	jumperFastExitWindow = 3 * time.Second
	// Consecutive immediate failures tolerated before automatic restarts stop.
	jumperMaxFastFailures = 5
)

// JumperSettings is the persisted configuration of the bundled yggdrasil-jumper.
//
// The jumper reduces latency between two Yggdrasil nodes by hole-punching a
// direct connection over the internet, so traffic stops traversing intermediate
// routers. It needs nothing but the local admin socket and internet access.
type JumperSettings struct {
	Enabled     bool     `json:"enabled"`
	ListenPort  int      `json:"listen_port"`
	AdminListen string   `json:"admin_listen,omitempty"`
	STUNServers []string `json:"stun_servers"`
	Protocols   []string `json:"protocols"`
	LogLevel    string   `json:"log_level"`
	AllowIPv4   bool     `json:"allow_ipv4"`
	AllowIPv6   bool     `json:"allow_ipv6"`
	AutoRestart bool     `json:"auto_restart"`

	// AdvancedTOML replaces the generated configuration verbatim when set, so
	// every upstream jumper option (wireguard bridging, yggdrasil_dpi, whitelist,
	// traversal retry tuning, ...) stays reachable without a dedicated form.
	AdvancedTOML string `json:"advanced_toml,omitempty"`
}

// JumperStatus is the runtime view rendered by the UI.
type JumperStatus struct {
	Available     bool       `json:"available"`
	Binary        string     `json:"binary"`
	Version       string     `json:"version,omitempty"`
	Running       bool       `json:"running"`
	PID           int        `json:"pid,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	UptimeSeconds float64    `json:"uptime_seconds,omitempty"`
	Restarts      int        `json:"restarts"`
	// Suspended is set when the process kept dying immediately and the
	// supervisor gave up restarting it until the next manual start.
	Suspended      bool     `json:"suspended,omitempty"`
	LastExit       string   `json:"last_exit,omitempty"`
	LastError      string   `json:"last_error,omitempty"`
	ConfigPath     string   `json:"config_path"`
	ListenPort     int      `json:"listen_port"`
	Bridges        int64    `json:"bridges"`
	BridgeFailures int64    `json:"bridge_failures"`
	DirectPeers    int      `json:"direct_peers"`
	Logs           []string `json:"logs"`
}

type jumperResponse struct {
	Settings JumperSettings `json:"settings"`
	Status   JumperStatus   `json:"status"`
	Config   string         `json:"config"`
	// DefaultSTUNServers is the tested default list, offered in the UI as a
	// one-click fill for installations that still carry an older server list.
	DefaultSTUNServers []string `json:"default_stun_servers"`
}

// defaultSTUNServers opens with servers measured to work from mainland China
// (7-22 ms in testing) and keeps two widely reachable international ones as a
// fallback, because a lookup only needs a single responsive server.
func defaultSTUNServers() []string {
	return []string{
		"stun.hitv.com:3478",
		"stun.douyucdn.cn:18000",
		"stun.chat.bilibili.com:3478",
		"stun.miwifi.com:3478",
		"stun.cdnbye.com:3478",
		"stun.cloudflare.com:3478",
		"stun.l.google.com:3478",
	}
}

func defaultJumperSettings() JumperSettings {
	return JumperSettings{
		// Direct connection acceleration is on by default: it only ever adds a
		// shortcut, and a failed hole punch leaves the original path untouched.
		Enabled:     true,
		ListenPort:  4701,
		STUNServers: defaultSTUNServers(),
		Protocols:   []string{"tcp", "quic"},
		LogLevel:    "info",
		AllowIPv4:   true,
		AllowIPv6:   false,
		AutoRestart: true,
	}
}

var jumperProtocols = []string{"tcp", "quic", "tls"}
var jumperLogLevels = []string{"off", "error", "warn", "info", "debug"}

func normalizeJumperSettings(s JumperSettings) (JumperSettings, error) {
	if s.ListenPort == 0 {
		s.ListenPort = 4701
	}
	if s.ListenPort < 1 || s.ListenPort > 65535 {
		return s, fmt.Errorf("listen_port must be between 1 and 65535")
	}

	protocols := make([]string, 0, len(s.Protocols))
	for _, p := range s.Protocols {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if !jumperKnown(jumperProtocols, p) {
			return s, fmt.Errorf("unsupported peering protocol %q (supported: %s)", p, strings.Join(jumperProtocols, ", "))
		}
		protocols = append(protocols, p)
	}
	if len(protocols) == 0 {
		return s, errors.New("at least one peering protocol is required")
	}
	sort.Strings(protocols)
	s.Protocols = protocols

	servers := make([]string, 0, len(s.STUNServers))
	for _, server := range s.STUNServers {
		server = strings.TrimSpace(server)
		if server == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(server); err != nil {
			return s, fmt.Errorf("STUN server %q must look like host:port", server)
		}
		servers = append(servers, server)
	}
	if len(servers) == 0 {
		return s, errors.New("at least one STUN server is required to discover the external address")
	}
	s.STUNServers = servers

	s.LogLevel = strings.ToLower(strings.TrimSpace(s.LogLevel))
	if s.LogLevel == "" {
		s.LogLevel = "info"
	}
	if !jumperKnown(jumperLogLevels, s.LogLevel) {
		return s, fmt.Errorf("unsupported log level %q (supported: %s)", s.LogLevel, strings.Join(jumperLogLevels, ", "))
	}

	s.AdminListen = strings.TrimSpace(s.AdminListen)
	if s.AdminListen != "" && !strings.HasPrefix(s.AdminListen, "unix://") && !strings.HasPrefix(s.AdminListen, "tcp://") {
		return s, errors.New("admin listen must start with unix:// or tcp://")
	}

	if !s.AllowIPv4 && !s.AllowIPv6 {
		return s, errors.New("either IPv4 or IPv6 must be allowed")
	}

	return s, nil
}

func jumperKnown(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// JumperManager supervises the bundled yggdrasil-jumper process.
type JumperManager struct {
	mu         sync.Mutex
	binary     string
	configPath string
	settings   JumperSettings
	onEvent    func(level, category, format string, args ...any)

	cmd       *exec.Cmd
	running   bool
	pid       int
	startedAt time.Time
	restarts  int
	lastExit  string
	lastError string
	bridges   int64
	failures  int64
	logs      []string

	// Consecutive immediate failures, and whether restarts were suspended.
	fastFailures int
	suspended    bool

	// Restart backoff bounds; overridable so tests do not have to wait.
	restartDelayBase time.Duration
	restartDelayMax  time.Duration

	binErr     error
	binChecked bool
	version    string

	cancel context.CancelFunc
	done   chan struct{}
	// firstStart carries the outcome of the first spawn after Start.
	firstStart chan error
}

func NewJumperManager(binary, configPath string) *JumperManager {
	return &JumperManager{
		binary:           binary,
		configPath:       configPath,
		logs:             []string{},
		restartDelayBase: jumperRestartDelay,
		restartDelayMax:  jumperMaxRestartDelay,
	}
}

func (m *JumperManager) SetEventSink(fn func(level, category, format string, args ...any)) {
	m.mu.Lock()
	m.onEvent = fn
	m.mu.Unlock()
}

func (m *JumperManager) event(level, category, format string, args ...any) {
	m.mu.Lock()
	sink := m.onEvent
	m.mu.Unlock()
	if sink != nil {
		sink(level, category, format, args...)
	}
}

func (m *JumperManager) appendLog(line string) {
	line = strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(line) == "" {
		return
	}
	m.mu.Lock()
	m.logs = append(m.logs, line)
	if len(m.logs) > jumperLogCapacity {
		m.logs = m.logs[len(m.logs)-jumperLogCapacity:]
	}
	switch {
	case strings.Contains(line, "NAT traversal failed") || strings.Contains(line, "NAT traversal unsuccessful"):
		m.failures++
	}
	if strings.Contains(line, "Bridge") && strings.Contains(line, "Connected") {
		m.bridges++
	}
	if strings.Contains(line, "ERROR") {
		m.lastError = line
	}
	m.mu.Unlock()
}

// renderConfig produces the TOML handed to the jumper. Only keys understood by
// upstream are emitted: unknown keys make the jumper refuse to start, because
// its configuration parser uses deny_unknown_fields.
func (m *JumperManager) renderConfig(settings JumperSettings, adminListen string) string {
	var b strings.Builder
	b.WriteString("# 由 yggdrasil-ui 生成，请勿手工编辑；需要完全自定义时在界面上启用「高级配置」。\n")
	fmt.Fprintf(&b, "yggdrasil_admin_listen = [%s]\n", quoteTOMLList([]string{adminListen}))
	b.WriteString("yggdrasil_admin_reconnect = true\n")
	fmt.Fprintf(&b, "listen_port = %d\n", settings.ListenPort)
	fmt.Fprintf(&b, "yggdrasil_protocols = [%s]\n", quoteTOMLList(settings.Protocols))
	fmt.Fprintf(&b, "allow_ipv4 = %t\n", settings.AllowIPv4)
	fmt.Fprintf(&b, "allow_ipv6 = %t\n", settings.AllowIPv6)
	fmt.Fprintf(&b, "stun_servers = [%s]\n", quoteTOMLList(settings.STUNServers))
	b.WriteString("stun_randomize = true\n")
	return b.String()
}

func quoteTOMLList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, strconv.Quote(value))
	}
	return strings.Join(quoted, ", ")
}

// effectiveConfig returns the configuration that would be written for the given
// settings plus the admin socket it targets.
func (m *JumperManager) effectiveConfig(settings JumperSettings, fallbackAdmin string) string {
	if strings.TrimSpace(settings.AdvancedTOML) != "" {
		return settings.AdvancedTOML
	}
	adminListen := settings.AdminListen
	if adminListen == "" {
		adminListen = fallbackAdmin
	}
	return m.renderConfig(settings, adminListen)
}

func (m *JumperManager) writeConfig(settings JumperSettings, fallbackAdmin string) error {
	config := m.effectiveConfig(settings, fallbackAdmin)
	if err := os.MkdirAll(filepath.Dir(m.configPath), 0700); err != nil {
		return err
	}
	return writeFileAtomic(m.configPath, []byte(config))
}

func (m *JumperManager) binaryAvailable() (string, bool) {
	m.mu.Lock()
	if m.binChecked {
		err, version := m.binErr, m.version
		m.mu.Unlock()
		return version, err == nil
	}
	m.mu.Unlock()

	version := ""
	var err error
	if _, statErr := os.Stat(m.binary); statErr != nil {
		err = statErr
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, runErr := exec.CommandContext(ctx, m.binary, "--version").CombinedOutput()
		cancel()
		if runErr != nil {
			err = fmt.Errorf("%w: %s", runErr, strings.TrimSpace(string(out)))
		} else {
			version = strings.TrimSpace(string(out))
		}
	}

	m.mu.Lock()
	m.binChecked, m.binErr, m.version = true, err, version
	m.mu.Unlock()
	return version, err == nil
}

// Apply persists settings and reconciles the running process with them.
func (m *JumperManager) Apply(settings JumperSettings, fallbackAdmin string) error {
	settings, err := normalizeJumperSettings(settings)
	if err != nil {
		return err
	}
	if err := m.writeConfig(settings, fallbackAdmin); err != nil {
		return fmt.Errorf("write jumper config: %w", err)
	}

	m.mu.Lock()
	wasRunning := m.running
	m.settings = settings
	m.mu.Unlock()

	if !settings.Enabled {
		if wasRunning {
			m.Stop()
			m.event("info", "jumper", "已停止直连加速")
		}
		return nil
	}
	if wasRunning {
		m.Stop()
	}
	return m.Start()
}

func (m *JumperManager) settingsSnapshot() JumperSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// Start launches the supervisor loop. It is a no-op when the process is already
// running or the binary is missing. It returns once the first spawn attempt has
// happened, so callers immediately observe the real process state.
func (m *JumperManager) Start() error {
	if _, ok := m.binaryAvailable(); !ok {
		return fmt.Errorf("yggdrasil-jumper binary is not available at %s", m.binary)
	}

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	firstStart := make(chan error, 1)
	m.cancel = cancel
	m.done = make(chan struct{})
	m.firstStart = firstStart
	m.restarts = 0
	m.lastExit = ""
	m.fastFailures = 0
	m.suspended = false
	m.mu.Unlock()

	go m.runLoop(ctx)

	select {
	case err := <-firstStart:
		return err
	case <-time.After(jumperStartTimeout):
		return nil
	}
}

// signalFirstStart reports the outcome of the first spawn to a waiting Start.
func (m *JumperManager) signalFirstStart(err error) {
	m.mu.Lock()
	first := m.firstStart
	m.firstStart = nil
	m.mu.Unlock()
	if first == nil {
		return
	}
	select {
	case first <- err:
	default:
	}
}

// Stop terminates the supervisor loop and the child process.
func (m *JumperManager) Stop() {
	m.mu.Lock()
	cancel, done := m.cancel, m.done
	m.cancel, m.done = nil, nil
	cmd := m.cmd
	m.mu.Unlock()

	if cancel == nil {
		return
	}
	cancel()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(jumperStopTimeout):
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}

	m.mu.Lock()
	m.running, m.pid, m.cmd = false, 0, nil
	m.mu.Unlock()
}

func (m *JumperManager) autoRestart() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings.AutoRestart
}

func (m *JumperManager) runLoop(ctx context.Context) {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		defer close(done)
	}

	delay := m.initialRestartDelay()
	first := true
	for {
		if ctx.Err() != nil {
			return
		}

		settings := m.settingsSnapshot()
		cmd := exec.CommandContext(ctx, m.binary,
			"--config", m.configPath,
			"--loglevel", settings.LogLevel,
			"--no-color",
			"--reconnect")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			m.setLastError(fmt.Sprintf("pipe: %v", err))
			m.signalFirstStart(err)
			return
		}
		cmd.Stderr = cmd.Stdout

		if err := cmd.Start(); err != nil {
			m.setLastError(fmt.Sprintf("start: %v", err))
			m.signalFirstStart(fmt.Errorf("start yggdrasil-jumper: %w", err))
			if !settings.AutoRestart || m.registerFastFailure(err.Error()) {
				return
			}
			m.event("error", "jumper", "启动 yggdrasil-jumper 失败：%v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = m.nextRestartDelay(delay)
			continue
		}

		m.mu.Lock()
		m.cmd, m.pid, m.running = cmd, cmd.Process.Pid, true
		m.startedAt = time.Now().UTC()
		if !first {
			m.restarts++
		}
		m.mu.Unlock()
		if first {
			first = false
			m.event("info", "jumper", "已启动直连加速（监听端口 %d，日志级别 %s）", settings.ListenPort, settings.LogLevel)
		}
		m.signalFirstStart(nil)

		scanDone := make(chan struct{})
		go func() {
			defer close(scanDone)
			scanner := bufio.NewScanner(stdout)
			scanner.Buffer(make([]byte, 0, 64*1024), jumperScanBuffer)
			for scanner.Scan() {
				m.appendLog(scanner.Text())
			}
		}()

		waitErr := cmd.Wait()
		<-scanDone

		m.mu.Lock()
		m.running, m.pid, m.cmd = false, 0, nil
		ranFor := time.Since(m.startedAt)
		if waitErr != nil {
			m.lastExit = waitErr.Error()
		} else {
			m.lastExit = "exit status 0"
		}
		exitText := m.lastExit
		m.mu.Unlock()

		if ctx.Err() != nil {
			return
		}
		if !m.autoRestart() {
			m.event("warn", "jumper", "yggdrasil-jumper 已退出（%s），未启用自动重启", exitText)
			return
		}

		// Dying right after start-up means something structural is wrong (for
		// example the punch port is taken or the config was rejected), so stop
		// after a few attempts instead of restarting forever.
		if ranFor < jumperFastExitWindow {
			if m.registerFastFailure(exitText) {
				return
			}
		} else {
			m.mu.Lock()
			m.fastFailures = 0
			m.mu.Unlock()
		}

		m.event("warn", "jumper", "yggdrasil-jumper 意外退出（%s），%s 后重启", exitText, delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = m.nextRestartDelay(delay)
	}
}

// registerFastFailure counts a start-up failure that never reached a working
// state and reports whether automatic restarts should stop.
func (m *JumperManager) registerFastFailure(detail string) bool {
	m.mu.Lock()
	m.fastFailures++
	failures := m.fastFailures
	m.mu.Unlock()
	if failures < jumperMaxFastFailures {
		return false
	}

	message := fmt.Sprintf(
		"连续 %d 次启动失败或启动后立即退出（%s），已暂停自动重启；请检查配置文件是否合法、Yggdrasil 网内端口 %d 是否已被占用，修好后点「启动」重试",
		failures, detail, m.settingsSnapshot().ListenPort)
	m.setLastError(message)
	m.mu.Lock()
	m.suspended = true
	m.mu.Unlock()
	m.event("error", "jumper", "%s", message)
	return true
}

func (m *JumperManager) initialRestartDelay() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restartDelayBase <= 0 {
		return jumperRestartDelay
	}
	return m.restartDelayBase
}

func (m *JumperManager) nextRestartDelay(current time.Duration) time.Duration {
	m.mu.Lock()
	max := m.restartDelayMax
	m.mu.Unlock()
	if max <= 0 {
		max = jumperMaxRestartDelay
	}
	next := current * 2
	if next > max {
		return max
	}
	return next
}

func (m *JumperManager) setLastError(message string) {
	m.mu.Lock()
	m.lastError = message
	m.mu.Unlock()
}

func (m *JumperManager) Status() JumperStatus {
	_, available := m.binaryAvailable()

	m.mu.Lock()
	defer m.mu.Unlock()

	status := JumperStatus{
		Available:      available,
		Binary:         m.binary,
		Version:        m.version,
		Running:        m.running,
		PID:            m.pid,
		Restarts:       m.restarts,
		Suspended:      m.suspended,
		LastExit:       m.lastExit,
		LastError:      m.lastError,
		ConfigPath:     m.configPath,
		ListenPort:     m.settings.ListenPort,
		Bridges:        m.bridges,
		BridgeFailures: m.failures,
	}
	if !available && m.binErr != nil {
		status.LastError = m.binErr.Error()
	}
	if m.running && !m.startedAt.IsZero() {
		started := m.startedAt
		status.StartedAt = &started
		status.UptimeSeconds = time.Since(started).Seconds()
	}
	if len(m.logs) > jumperLogLines {
		status.Logs = append([]string{}, m.logs[len(m.logs)-jumperLogLines:]...)
	} else {
		status.Logs = append([]string{}, m.logs...)
	}
	return status
}

// ClearLogs drops the buffered log lines.
func (m *JumperManager) ClearLogs() {
	m.mu.Lock()
	m.logs = []string{}
	m.mu.Unlock()
}

func (a *App) readJumperSettings() (JumperSettings, error) {
	settings := defaultJumperSettings()
	data, err := os.ReadFile(a.jumperSettingsFile)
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
		return settings, fmt.Errorf("decode jumper settings: %w", err)
	}
	normalized, err := normalizeJumperSettings(settings)
	if err != nil {
		return defaultJumperSettings(), err
	}
	return normalized, nil
}

func (a *App) writeJumperSettings(settings JumperSettings) error {
	settings, err := normalizeJumperSettings(settings)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.jumperSettingsFile), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(a.jumperSettingsFile, append(data, '\n'))
}

func (a *App) jumperPayload() jumperResponse {
	settings := a.jumper.settingsSnapshot()
	status := a.jumper.Status()
	status.DirectPeers = a.jumperDirectPeers()
	return jumperResponse{
		Settings:           settings,
		Status:             status,
		Config:             a.jumper.effectiveConfig(settings, a.adminEndpoint),
		DefaultSTUNServers: defaultSTUNServers(),
	}
}

// jumperDirectPeers counts peerings whose remote URI is a loopback address —
// those are exactly the bridges the jumper installs into the router.
func (a *App) jumperDirectPeers() int {
	count := 0
	for _, peer := range a.node.Snapshot().Peers {
		if !peer.Up {
			continue
		}
		host := peer.Source
		if idx := strings.Index(host, "://"); idx >= 0 {
			host = host[idx+3:]
		}
		if idx := strings.LastIndex(host, ":"); idx >= 0 {
			host = host[:idx]
		}
		host = strings.Trim(host, "[]")
		if host == "127.0.0.1" || host == "::1" || host == "localhost" {
			count++
		}
	}
	return count
}

func (a *App) handleJumper(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.jumperPayload())
}

func (a *App) handleUpdateJumper(w http.ResponseWriter, r *http.Request) {
	var request JumperSettings
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid jumper settings: %w", err))
		return
	}
	if _, err := normalizeJumperSettings(request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := a.writeJumperSettings(request); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.jumper.Apply(request, a.adminEndpoint); err != nil {
		a.event("warn", "jumper", "应用直连加速配置失败：%v", err)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	a.event("info", "jumper", "直连加速配置已更新（%s）", jumperSummary(request))
	writeJSON(w, http.StatusOK, a.jumperPayload())
}

func jumperSummary(settings JumperSettings) string {
	if !settings.Enabled {
		return "已停用"
	}
	return fmt.Sprintf("网内端口 %d，协议 %s", settings.ListenPort, strings.Join(settings.Protocols, "/"))
}

func (a *App) handleStartJumper(w http.ResponseWriter, r *http.Request) {
	settings := a.jumper.settingsSnapshot()
	if body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)); err == nil && len(strings.TrimSpace(string(body))) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&settings); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid jumper settings: %w", err))
			return
		}
	}
	settings.Enabled = true
	if _, err := normalizeJumperSettings(settings); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := a.writeJumperSettings(settings); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.jumper.Apply(settings, a.adminEndpoint); err != nil {
		a.event("warn", "jumper", "启动直连加速失败：%v", err)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.jumperPayload())
}

func (a *App) handleStopJumper(w http.ResponseWriter, _ *http.Request) {
	settings := a.jumper.settingsSnapshot()
	settings.Enabled = false
	if err := a.writeJumperSettings(settings); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.jumper.Apply(settings, a.adminEndpoint); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.jumperPayload())
}

func (a *App) handleClearJumperLogs(w http.ResponseWriter, _ *http.Request) {
	a.jumper.ClearLogs()
	writeJSON(w, http.StatusOK, a.jumperPayload())
}

// startJumperFromSettings launches the jumper when it was enabled the last time
// the application ran. Direct acceleration is enabled by default, so a fresh
// install starts it without any configuration; the effective settings are
// written out so the file always shows what is actually running.
func (a *App) startJumperFromSettings() {
	settings, err := a.readJumperSettings()
	if err != nil {
		log.Printf("read jumper settings: %v", err)
		settings = defaultJumperSettings()
	}
	if err := a.writeJumperSettings(settings); err != nil {
		log.Printf("persist jumper settings: %v", err)
	}
	if err := a.jumper.Apply(settings, a.adminEndpoint); err != nil {
		if settings.Enabled {
			log.Printf("start jumper: %v", err)
			a.event("warn", "jumper", "启动直连加速失败：%v", err)
		}
	}
}
