package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Reading /proc/net/dev is a procfs read of a few kilobytes: no packet
	// capture, no syscalls in the data path.
	netDevPath         = "/proc/net/dev"
	netDevPollInterval = 5 * time.Second
	// Rates are only meaningful when the previous sample is close enough.
	netDevRateWindow = 60 * time.Second
	// The API samples on demand when the cached snapshot is older than this.
	netDevStaleAfter = 10 * time.Second
	// Machines can carry hundreds of container bridges; the API returns the
	// busiest ones by default and the full list only when asked (?limit=0).
	netDevDefaultLimit = 20
)

// NetInterface is one row of /proc/net/dev plus a rate derived from the
// previous sample.
type NetInterface struct {
	Name      string  `json:"name"`
	Up        bool    `json:"up"`
	Loopback  bool    `json:"loopback"`
	Overlay   bool    `json:"overlay"`
	RXBytes   uint64  `json:"rx_bytes"`
	TXBytes   uint64  `json:"tx_bytes"`
	RXRateBps float64 `json:"rx_rate_bps"`
	TXRateBps float64 `json:"tx_rate_bps"`
	RXErrors  uint64  `json:"rx_errors"`
	TXErrors  uint64  `json:"tx_errors"`
	RXDropped uint64  `json:"rx_dropped"`
	TXDropped uint64  `json:"tx_dropped"`
}

// Total sums the counters of every interface of the machine.
func (n NetInterface) TotalBytes() uint64 { return n.RXBytes + n.TXBytes }

// NetSnapshot is the whole-machine interface view.
type NetSnapshot struct {
	Available     bool           `json:"available"`
	Source        string         `json:"source"`
	Interfaces    []NetInterface `json:"interfaces"`
	Total         NetInterface   `json:"total"`
	InterfaceNum  int            `json:"interface_count"`
	Truncated     bool           `json:"truncated,omitempty"`
	UpdatedAt     time.Time      `json:"updated_at"`
	SampledOnHost bool           `json:"sampled_on_host"`
	Error         string         `json:"error,omitempty"`
}

// NetCollector samples whole-machine interface counters from procfs.
type NetCollector struct {
	mu       sync.RWMutex
	path     string
	sysfsDir string
	prev     map[string]NetInterface
	prevAt   time.Time
	snapshot NetSnapshot
}

func NewNetCollector(path string) *NetCollector {
	return &NetCollector{path: path, sysfsDir: "/sys/class/net"}
}

// parseNetDev reads the table printed by the kernel. Format per line:
//
//	eth0: rx_bytes rx_packets rx_errs rx_drop rx_fifo rx_frame rx_compressed rx_multicast \
//	      tx_bytes tx_packets tx_errs tx_drop tx_fifo tx_colls tx_carrier tx_compressed
func parseNetDev(r io.Reader) ([]NetInterface, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)

	out := []NetInterface{}
	for scanner.Scan() {
		line := scanner.Text()
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue // the two header lines carry no colon
		}
		name := strings.TrimSpace(strings.ReplaceAll(line[:idx], "|", ""))
		if name == "" {
			continue
		}
		fields := strings.Fields(line[idx+1:])
		if len(fields) < 16 {
			continue
		}
		values := make([]uint64, 16)
		valid := true
		for i, field := range fields[:16] {
			value, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				valid = false
				break
			}
			values[i] = value
		}
		if !valid {
			continue
		}
		out = append(out, NetInterface{
			Name:      name,
			Loopback:  name == "lo",
			Overlay:   name == "ygg0",
			RXBytes:   values[0],
			RXErrors:  values[2],
			RXDropped: values[3],
			TXBytes:   values[8],
			TXErrors:  values[10],
			TXDropped: values[11],
		})
	}
	return out, scanner.Err()
}

func readNetDev(path string) ([]NetInterface, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return parseNetDev(file)
}

// interfaceUp reports the link state from sysfs; "unknown" is treated as up,
// which is what loopback and most virtual devices report.
func (c *NetCollector) interfaceUp(name string) bool {
	data, err := os.ReadFile(filepath.Join(c.sysfsDir, name, "operstate"))
	if err != nil {
		return true
	}
	state := strings.TrimSpace(string(data))
	return state == "up" || state == "unknown"
}

func ratePerSecond(previous, current uint64, elapsed float64) float64 {
	if elapsed <= 0 || current < previous {
		return 0 // counter reset or interface recreated
	}
	return float64(current-previous) / elapsed
}

// Sample reads the counters and derives rates from the previous reading.
func (c *NetCollector) Sample() NetSnapshot {
	interfaces, err := readNetDev(c.path)
	now := time.Now().UTC()

	c.mu.Lock()
	defer c.mu.Unlock()

	if err != nil {
		c.snapshot = NetSnapshot{
			Available:  false,
			Source:     c.path,
			Interfaces: []NetInterface{},
			UpdatedAt:  now,
			Error:      err.Error(),
		}
		if errors.Is(err, os.ErrNotExist) {
			c.snapshot.Error = "此平台没有 /proc/net/dev（仅 Linux 支持整机网卡统计）"
		}
		return c.snapshot
	}

	elapsed := now.Sub(c.prevAt).Seconds()
	rateable := len(c.prev) > 0 && elapsed > 0 && elapsed <= netDevRateWindow.Seconds()
	total := NetInterface{Name: "全部接口"}
	for i := range interfaces {
		if rateable {
			if previous, ok := c.prev[interfaces[i].Name]; ok {
				interfaces[i].RXRateBps = ratePerSecond(previous.RXBytes, interfaces[i].RXBytes, elapsed)
				interfaces[i].TXRateBps = ratePerSecond(previous.TXBytes, interfaces[i].TXBytes, elapsed)
			}
		}
		interfaces[i].Up = c.interfaceUp(interfaces[i].Name)
		total.RXRateBps += interfaces[i].RXRateBps
		total.TXRateBps += interfaces[i].TXRateBps
		total.RXBytes += interfaces[i].RXBytes
		total.TXBytes += interfaces[i].TXBytes
		total.RXErrors += interfaces[i].RXErrors
		total.TXErrors += interfaces[i].TXErrors
		total.RXDropped += interfaces[i].RXDropped
		total.TXDropped += interfaces[i].TXDropped
	}

	// Busiest first, so a machine with a hundred bridges still reads top-down.
	sort.SliceStable(interfaces, func(i, j int) bool {
		if interfaces[i].TotalBytes() != interfaces[j].TotalBytes() {
			return interfaces[i].TotalBytes() > interfaces[j].TotalBytes()
		}
		return interfaces[i].Name < interfaces[j].Name
	})

	c.prev = make(map[string]NetInterface, len(interfaces))
	for _, iface := range interfaces {
		c.prev[iface.Name] = iface
	}
	c.prevAt = now

	c.snapshot = NetSnapshot{
		Available:    true,
		Source:       c.path,
		Interfaces:   interfaces,
		Total:        total,
		InterfaceNum: len(interfaces),
		UpdatedAt:    now,
		// With host networking these are the host's interfaces; in an isolated
		// container network namespace they are the container's.
		SampledOnHost: true,
	}
	return c.snapshot
}

// Snapshot returns the cached reading, refreshing it when it went stale so the
// first page load after an idle period is not empty.
func (c *NetCollector) Snapshot() NetSnapshot {
	c.mu.RLock()
	snapshot := c.snapshot
	c.mu.RUnlock()
	if snapshot.UpdatedAt.IsZero() || time.Since(snapshot.UpdatedAt) > netDevStaleAfter {
		return c.Sample()
	}
	return snapshot
}

// Watch keeps sampling in the background so rates stay meaningful.
func (c *NetCollector) Watch(ctx context.Context) {
	c.Sample()
	ticker := time.NewTicker(netDevPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.Sample()
		}
	}
}

func (a *App) handleInterfaces(w http.ResponseWriter, r *http.Request) {
	snapshot := a.netdev.Snapshot()

	limit := netDevDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("limit must be a non-negative integer"))
			return
		}
		limit = parsed
	}

	// Total and interface_count always describe the whole machine.
	if limit > 0 && len(snapshot.Interfaces) > limit {
		snapshot.Interfaces = append([]NetInterface{}, snapshot.Interfaces[:limit]...)
		snapshot.Truncated = true
	}
	writeJSON(w, http.StatusOK, snapshot)
}
