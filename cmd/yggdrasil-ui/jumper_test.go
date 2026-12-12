package main

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNormalizeJumperSettingsDefaults(t *testing.T) {
	settings, err := normalizeJumperSettings(JumperSettings{})
	if err == nil {
		t.Fatalf("expected an error for empty settings")
	}
	_ = settings

	settings, err = normalizeJumperSettings(defaultJumperSettings())
	if err != nil {
		t.Fatalf("defaults must be valid: %v", err)
	}
	if settings.ListenPort != 4701 {
		t.Fatalf("unexpected default port: %d", settings.ListenPort)
	}
	if strings.Join(settings.Protocols, ",") != "quic,tcp" {
		t.Fatalf("protocols should be normalized and sorted: %v", settings.Protocols)
	}
	if settings.LogLevel != "info" {
		t.Fatalf("unexpected default log level: %q", settings.LogLevel)
	}
}

func TestNormalizeJumperSettingsRejectsBadInput(t *testing.T) {
	cases := map[string]JumperSettings{
		"port range":        {ListenPort: 70000, Protocols: []string{"tcp"}, STUNServers: []string{"stun.l.google.com:3478"}, AllowIPv4: true},
		"unknown proto":     {ListenPort: 4701, Protocols: []string{"sctp"}, STUNServers: []string{"stun.l.google.com:3478"}, AllowIPv4: true},
		"no protocols":      {ListenPort: 4701, Protocols: []string{" "}, STUNServers: []string{"stun.l.google.com:3478"}, AllowIPv4: true},
		"stun without port": {ListenPort: 4701, Protocols: []string{"tcp"}, STUNServers: []string{"stun.l.google.com"}, AllowIPv4: true},
		"no stun":           {ListenPort: 4701, Protocols: []string{"tcp"}, STUNServers: []string{"  "}, AllowIPv4: true},
		"bad log level":     {ListenPort: 4701, Protocols: []string{"tcp"}, STUNServers: []string{"stun.l.google.com:3478"}, LogLevel: "verbose", AllowIPv4: true},
		"bad admin":         {ListenPort: 4701, Protocols: []string{"tcp"}, STUNServers: []string{"stun.l.google.com:3478"}, AdminListen: "http://localhost", AllowIPv4: true},
		"no address family": {ListenPort: 4701, Protocols: []string{"tcp"}, STUNServers: []string{"stun.l.google.com:3478"}},
	}
	for name, settings := range cases {
		if _, err := normalizeJumperSettings(settings); err == nil {
			t.Fatalf("%s: expected validation error", name)
		}
	}
}

func TestRenderJumperConfigUsesExpectedKeys(t *testing.T) {
	manager := NewJumperManager("/nonexistent", filepath.Join(t.TempDir(), "jumper.conf"))
	settings, err := normalizeJumperSettings(defaultJumperSettings())
	if err != nil {
		t.Fatalf("defaults must be valid: %v", err)
	}
	config := manager.renderConfig(settings, "unix:///run/yggdrasil/admin.sock")

	for _, want := range []string{
		`yggdrasil_admin_listen = ["unix:///run/yggdrasil/admin.sock"]`,
		"yggdrasil_admin_reconnect = true",
		"listen_port = 4701",
		`yggdrasil_protocols = ["quic", "tcp"]`,
		"allow_ipv4 = true",
		"allow_ipv6 = false",
		`stun_servers = ["stun.hitv.com:3478", "stun.douyucdn.cn:18000"`,
		"stun_randomize = true",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("generated config is missing %q:\n%s", want, config)
		}
	}
}

func TestEffectiveConfigPrefersAdvancedTOML(t *testing.T) {
	manager := NewJumperManager("/nonexistent", filepath.Join(t.TempDir(), "jumper.conf"))
	settings := defaultJumperSettings()
	settings.AdvancedTOML = "listen_port = 1234\nwireguard = true\n"

	config := manager.effectiveConfig(settings, "unix:///run/yggdrasil/admin.sock")
	if config != settings.AdvancedTOML {
		t.Fatalf("advanced TOML must be used verbatim, got:\n%s", config)
	}

	settings.AdvancedTOML = "   "
	if !strings.Contains(manager.effectiveConfig(settings, "unix:///x.sock"), "yggdrasil_admin_listen") {
		t.Fatalf("blank advanced TOML must fall back to the generated config")
	}
}

// fakeJumper writes a stand-in for the jumper binary: it answers --version,
// prints a couple of log lines and then idles until it is killed.
func fakeJumper(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub requires a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "fake-jumper")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "yggdrasil-jumper 0.0.0-test"
  exit 0
fi
echo "INFO Admin API: Connected to unix:///run/yggdrasil/admin.sock"
echo "DEBUG NAT traversal: NAT traversal unsuccessful"
echo "INFO Bridge: Connected"
while true; do sleep 0.2; done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return path
}

func TestJumperManagerSupervisesProcess(t *testing.T) {
	binary := fakeJumper(t)
	configPath := filepath.Join(t.TempDir(), "jumper.conf")
	manager := NewJumperManager(binary, configPath)

	settings := defaultJumperSettings()
	settings.Enabled = true
	settings.AutoRestart = false
	settings.LogLevel = "debug"

	if err := manager.Apply(settings, "unix:///run/yggdrasil/admin.sock"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	defer manager.Stop()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status := manager.Status()
		if status.Running && status.Bridges == 1 && status.BridgeFailures == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	status := manager.Status()
	if !status.Available {
		t.Fatalf("stub binary should be detected as available")
	}
	if status.Version != "yggdrasil-jumper 0.0.0-test" {
		t.Fatalf("unexpected version: %q", status.Version)
	}
	if !status.Running || status.PID == 0 {
		t.Fatalf("process should be running: %+v", status)
	}
	if status.Bridges != 1 {
		t.Fatalf("expected 1 bridge log line, got %d (logs: %v)", status.Bridges, status.Logs)
	}
	if status.BridgeFailures != 1 {
		t.Fatalf("expected 1 traversal failure, got %d", status.BridgeFailures)
	}
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("config file should be written: %v", err)
	}

	manager.Stop()
	if manager.Status().Running {
		t.Fatalf("process should be stopped")
	}
}

func TestJumperManagerUnavailableBinary(t *testing.T) {
	manager := NewJumperManager(filepath.Join(t.TempDir(), "does-not-exist"), filepath.Join(t.TempDir(), "jumper.conf"))
	settings := defaultJumperSettings()
	settings.Enabled = true

	if err := manager.Apply(settings, "unix:///run/yggdrasil/admin.sock"); err == nil {
		t.Fatalf("expected an error when the binary is missing")
	}
	status := manager.Status()
	if status.Available || status.Running {
		t.Fatalf("unavailable binary must not run: %+v", status)
	}
	if status.LastError == "" {
		t.Fatalf("expected a last error for the missing binary")
	}
}

func TestJumperSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	app := &App{jumperSettingsFile: filepath.Join(dir, "jumper.json")}

	settings := defaultJumperSettings()
	settings.Enabled = true
	settings.ListenPort = 4777
	settings.STUNServers = []string{"stun.example.org:3478", "stun.l.google.com:3478"}
	settings.Protocols = []string{"tls"}
	settings.AdvancedTOML = "listen_port = 4777\n"

	if err := app.writeJumperSettings(settings); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := app.readJumperSettings()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if loaded.ListenPort != 4777 || !loaded.Enabled || strings.Join(loaded.Protocols, ",") != "tls" {
		t.Fatalf("round trip mismatch: %+v", loaded)
	}
	if len(loaded.STUNServers) != 2 {
		t.Fatalf("stun servers lost: %+v", loaded.STUNServers)
	}
	if loaded.AdvancedTOML == "" {
		t.Fatalf("advanced TOML lost")
	}
}

func TestJumperDirectPeersCountsLoopbackPeerings(t *testing.T) {
	app := &App{}
	app.node = NewNodeCollector("unix:///nonexistent")
	app.node.mu.Lock()
	app.node.snapshot.Peers = []NodePeer{
		{IP: "200::1", Source: "tcp://127.0.0.1:39001", Up: true},
		{IP: "200::2", Source: "tls://[::1]:39002", Up: true},
		{IP: "200::3", Source: "tls://peer.example.org:1234", Up: true},
		{IP: "200::4", Source: "tcp://127.0.0.1:39003", Up: false},
	}
	app.node.mu.Unlock()

	if got := app.jumperDirectPeers(); got != 2 {
		t.Fatalf("expected 2 direct peers, got %d", got)
	}
}

func TestDefaultJumperSettingsEnableAcceleration(t *testing.T) {
	settings := defaultJumperSettings()
	if !settings.Enabled {
		t.Fatalf("direct connection acceleration should be enabled by default")
	}
	if !settings.AutoRestart {
		t.Fatalf("auto restart should be enabled by default")
	}
	if _, err := normalizeJumperSettings(settings); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
}

// A process that dies right after start-up (taken punch port, rejected config)
// must not be restarted forever.
func TestJumperManagerSuspendsAfterRepeatedFastExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub requires a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "flaky-jumper")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "yggdrasil-jumper 0.0.0-test"
  exit 0
fi
echo "ERROR Failed to create socket: address already in use"
exit 1
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}

	manager := NewJumperManager(path, filepath.Join(t.TempDir(), "jumper.conf"))
	manager.restartDelayBase = 20 * time.Millisecond
	manager.restartDelayMax = 40 * time.Millisecond

	settings := defaultJumperSettings()
	if err := manager.Apply(settings, "unix:///run/yggdrasil/admin.sock"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	defer manager.Stop()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !manager.Status().Suspended {
		time.Sleep(20 * time.Millisecond)
	}

	status := manager.Status()
	if !status.Suspended {
		t.Fatalf("supervisor should suspend restarts after repeated fast exits: %+v", status)
	}
	if status.Running {
		t.Fatalf("process should not be running once suspended")
	}
	if !strings.Contains(status.LastError, "已暂停自动重启") {
		t.Fatalf("unexpected last error: %q", status.LastError)
	}
	if status.Restarts < jumperMaxFastFailures-1 {
		t.Fatalf("expected several restart attempts before suspending, got %d", status.Restarts)
	}
}

func TestDefaultSTUNServersAreUsableAndParsable(t *testing.T) {
	servers := defaultSTUNServers()
	if len(servers) < 3 {
		t.Fatalf("expected several STUN servers, got %v", servers)
	}
	// The fastest servers measured from mainland China must stay in the default
	// list, otherwise lookups fall back to slow international hosts.
	for _, want := range []string{"stun.hitv.com:3478", "stun.douyucdn.cn:18000", "stun.chat.bilibili.com:3478", "stun.miwifi.com:3478"} {
		found := false
		for _, server := range servers {
			if server == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("default STUN list is missing %s: %v", want, servers)
		}
	}
	for _, server := range servers {
		if _, _, err := net.SplitHostPort(server); err != nil {
			t.Fatalf("default STUN server %q is not host:port: %v", server, err)
		}
	}
	settings := defaultJumperSettings()
	if _, err := normalizeJumperSettings(settings); err != nil {
		t.Fatalf("defaults with the new STUN list must validate: %v", err)
	}
}
