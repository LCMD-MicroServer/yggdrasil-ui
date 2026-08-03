package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	metricsLiveInterval = 5 * time.Second
	metricsDayInterval  = 60 * time.Second
	metricsWeekInterval = 15 * time.Minute

	metricsLiveCapacity = 720  // 1 hour
	metricsDayCapacity  = 1440 // 24 hours
	metricsWeekCapacity = 672  // 7 days

	metricsPersistInterval = time.Minute
)

// Sample holds cumulative counters for a rule at a bucket timestamp.
// Consumers derive rates from consecutive samples.
type Sample struct {
	T           int64 `json:"t"`
	BytesIn     int64 `json:"bytes_in"`
	BytesOut    int64 `json:"bytes_out"`
	Connections int64 `json:"connections"`
	Active      int   `json:"active"`
}

type resolution struct {
	name     string
	interval time.Duration
	capacity int
	persist  bool
}

func metricResolutions() []resolution {
	return []resolution{
		{name: "live", interval: metricsLiveInterval, capacity: metricsLiveCapacity},
		{name: "day", interval: metricsDayInterval, capacity: metricsDayCapacity, persist: true},
		{name: "week", interval: metricsWeekInterval, capacity: metricsWeekCapacity, persist: true},
	}
}

type metricKey struct {
	res string
	key string
}

// MetricEntry is a cumulative snapshot of one rule (or aggregate) taken by the sampler.
type MetricEntry struct {
	Key         string
	BytesIn     int64
	BytesOut    int64
	Connections int64
	Active      int
}

// RuleMetric is the per-rule cumulative view used by the metrics sampler.
type RuleMetric struct {
	Key         string
	Name        string
	BytesIn     int64
	BytesOut    int64
	Connections int64
	Active      int
}

// MetricsStore keeps multi-resolution time series of forwarding metrics.
type MetricsStore struct {
	mu      sync.RWMutex
	path    string
	res     []resolution
	series  map[string]map[string][]Sample // res -> key -> samples (asc by T)
	cum     map[string]MetricEntry         // key -> latest cumulative entry
	flushed map[metricKey]int64            // res/key -> last bucket flushed
	stop    chan struct{}
	done    chan struct{}
}

func OpenMetrics(path string) (*MetricsStore, error) {
	s := &MetricsStore{
		path:    path,
		res:     metricResolutions(),
		series:  map[string]map[string][]Sample{},
		cum:     map[string]MetricEntry{},
		flushed: map[metricKey]int64{},
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	for _, r := range s.res {
		s.series[r.name] = map[string][]Sample{}
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	go s.runFlusher()
	return s, nil
}

// Record feeds cumulative snapshots in. A snapshot is flushed into every
// resolution whose bucket timestamp has advanced since the last flush.
func (s *MetricsStore) Record(now time.Time, entries []MetricEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		s.cum[e.Key] = e
	}
	for _, r := range s.res {
		bucket := now.Unix() - now.Unix()%int64(r.interval/time.Second)
		for key, e := range s.cum {
			fk := metricKey{res: r.name, key: key}
			if last, ok := s.flushed[fk]; ok && last >= bucket {
				continue
			}
			s.flushed[fk] = bucket
			list := s.series[r.name][key]
			list = append(list, Sample{T: bucket, BytesIn: e.BytesIn, BytesOut: e.BytesOut, Connections: e.Connections, Active: e.Active})
			if len(list) > r.capacity {
				list = list[len(list)-r.capacity:]
			}
			s.series[r.name][key] = list
		}
	}
}

// Remove drops all series for a key (e.g. a deleted rule).
func (s *MetricsStore) Remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cum, key)
	for name := range s.series {
		delete(s.series[name], key)
	}
	for k := range s.flushed {
		if k.key == key {
			delete(s.flushed, k)
		}
	}
}

// Query returns samples for the given keys (or all keys when empty).
// It returns the bucket interval in seconds and a copy of each series.
func (s *MetricsStore) Query(resName string, keys []string) (interval int64, out map[string][]Sample) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.res {
		if r.name != resName {
			continue
		}
		out = map[string][]Sample{}
		all := s.series[r.name]
		if len(keys) == 0 {
			for k, v := range all {
				out[k] = append([]Sample(nil), v...)
			}
		} else {
			for _, k := range keys {
				if v, ok := all[k]; ok {
					out[k] = append([]Sample(nil), v...)
				}
			}
		}
		return int64(r.interval / time.Second), out
	}
	return 0, nil
}

func (s *MetricsStore) load() error {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var raw map[string]map[string][]Sample
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, r := range s.res {
		if !r.persist {
			continue
		}
		for key, samples := range raw[r.name] {
			samples = pruneSamples(samples, now, r.interval, r.capacity)
			if len(samples) > 0 {
				s.series[r.name][key] = samples
			}
		}
	}
	return nil
}

func (s *MetricsStore) persist() error {
	s.mu.RLock()
	data := map[string]map[string][]Sample{}
	for _, r := range s.res {
		if !r.persist {
			continue
		}
		values := make(map[string][]Sample, len(s.series[r.name]))
		for k, v := range s.series[r.name] {
			values[k] = v
		}
		data[r.name] = values
	}
	s.mu.RUnlock()
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, raw)
}

func (s *MetricsStore) runFlusher() {
	defer close(s.done)
	ticker := time.NewTicker(metricsPersistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			_ = s.persist()
			return
		case <-ticker.C:
			if err := s.persist(); err != nil {
				log.Printf("persist metrics: %v", err)
			}
		}
	}
}

func (s *MetricsStore) Close() {
	close(s.stop)
	<-s.done
}

// pruneSamples keeps only samples within the capacity window, sorted by T
// with duplicate buckets collapsed to the newest sample.
func pruneSamples(samples []Sample, now int64, interval time.Duration, capacity int) []Sample {
	cutoff := now - int64(interval/time.Second)*int64(capacity)
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].T < samples[j].T })
	i := 0
	for i < len(samples) && samples[i].T < cutoff {
		i++
	}
	out := append([]Sample(nil), samples[i:]...)
	if len(out) < 2 {
		return out
	}
	dedup := out[:1]
	for _, s := range out[1:] {
		if s.T == dedup[len(dedup)-1].T {
			dedup[len(dedup)-1] = s
		} else {
			dedup = append(dedup, s)
		}
	}
	return dedup
}

// MetricsSampler feeds cumulative rule counters into the store every 5 seconds.
type MetricsSampler struct {
	store *MetricsStore
	rules func() []RuleMetric
	node  func() (bytesIn, bytesOut int64, ok bool)
}

func (m *MetricsSampler) Run(ctx context.Context) {
	ticker := time.NewTicker(metricsLiveInterval)
	defer ticker.Stop()
	m.sample(time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.sample(time.Now().UTC())
		}
	}
}

func (m *MetricsSampler) sample(now time.Time) {
	var all MetricEntry
	all.Key = "__all__"
	entries := []MetricEntry{}
	for _, rule := range m.rules() {
		entries = append(entries, MetricEntry{
			Key:         rule.Key,
			BytesIn:     rule.BytesIn,
			BytesOut:    rule.BytesOut,
			Connections: rule.Connections,
			Active:      rule.Active,
		})
		all.BytesIn += rule.BytesIn
		all.BytesOut += rule.BytesOut
		all.Connections += rule.Connections
		all.Active += rule.Active
	}
	entries = append(entries, all)
	if m.node != nil {
		if bytesIn, bytesOut, ok := m.node(); ok {
			entries = append(entries, MetricEntry{Key: "__node__", BytesIn: bytesIn, BytesOut: bytesOut})
		}
	}
	m.store.Record(now, entries)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
