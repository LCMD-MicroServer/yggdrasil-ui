package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

const (
	eventCapacity        = 500
	eventPersistInterval = 30 * time.Second
)

// Event is a single audit log entry.
type Event struct {
	T        int64  `json:"t"`
	Level    string `json:"level"`
	Category string `json:"category"`
	Message  string `json:"message"`
}

// EventLog keeps a bounded, persisted ring of recent events.
type EventLog struct {
	mu     sync.RWMutex
	path   string
	events []Event
	stop   chan struct{}
	done   chan struct{}
}

func OpenEventLog(path string) (*EventLog, error) {
	l := &EventLog{path: path, events: []Event{}, stop: make(chan struct{}), done: make(chan struct{})}
	if err := l.load(); err != nil {
		return nil, err
	}
	go l.runFlusher()
	return l, nil
}

func (l *EventLog) Append(level, category, message string) {
	l.mu.Lock()
	l.events = append(l.events, Event{T: time.Now().Unix(), Level: level, Category: category, Message: message})
	if len(l.events) > eventCapacity {
		l.events = l.events[len(l.events)-eventCapacity:]
	}
	l.mu.Unlock()
}

func (l *EventLog) Appendf(level, category, format string, args ...any) {
	l.Append(level, category, fmt.Sprintf(format, args...))
}

// List returns the newest events first, capped at limit.
func (l *EventLog) List(limit int) []Event {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if limit <= 0 || limit > len(l.events) {
		limit = len(l.events)
	}
	out := make([]Event, 0, limit)
	for i := len(l.events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, l.events[i])
	}
	return out
}

func (l *EventLog) load() error {
	data, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var events []Event
	if err := json.Unmarshal(data, &events); err != nil {
		return err
	}
	if len(events) > eventCapacity {
		events = events[len(events)-eventCapacity:]
	}
	l.events = events
	return nil
}

func (l *EventLog) persist() error {
	l.mu.RLock()
	data, err := json.Marshal(l.events)
	l.mu.RUnlock()
	if err != nil {
		return err
	}
	return writeFileAtomic(l.path, data)
}

func (l *EventLog) runFlusher() {
	defer close(l.done)
	ticker := time.NewTicker(eventPersistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			_ = l.persist()
			return
		case <-ticker.C:
			if err := l.persist(); err != nil {
				log.Printf("persist events: %v", err)
			}
		}
	}
}

func (l *EventLog) Close() {
	close(l.stop)
	<-l.done
}
