package fetcher

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Event kinds written to the event log (see the package doc).
const (
	KindFetchOK      = "fetch_ok"
	KindFetchFail    = "fetch_fail"
	KindParallelFail = "parallel_fail"
	KindStaleServed  = "stale_served"
	KindRevalidated  = "revalidated"
	KindNotModified  = "not_modified"
	KindNegCache     = "neg_cache"
)

// Event is one line of the event log.
type Event struct {
	TS     string `json:"ts"` // RFC 3339 UTC, millisecond precision
	Mirror string `json:"mirror"`
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Bytes  int64  `json:"bytes"`
	MS     int64  `json:"ms"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

// EventLogName is the file name of the event log inside <state_dir>/ondemand.
const EventLogName = "events.log"

// Default rotation policy.
const (
	DefaultEventLogMaxBytes = 64 << 20
	DefaultEventLogKeep     = 3
)

// EventLog appends JSON lines to a file and rotates it by size
// (events.log → events.log.1 → … → events.log.<keep>). It is safe for
// concurrent use; write errors are returned but never block serving.
type EventLog struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	keep     int
	f        *os.File
	size     int64
}

// OpenEventLog opens (creating dir and file) the log at path.
func OpenEventLog(path string, maxBytes int64, keep int) (*EventLog, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultEventLogMaxBytes
	}
	if keep <= 0 {
		keep = DefaultEventLogKeep
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("event log dir: %w", err)
	}
	l := &EventLog{path: path, maxBytes: maxBytes, keep: keep}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *EventLog) open() error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return fmt.Errorf("open event log: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat event log: %w", err)
	}
	l.f, l.size = f, fi.Size()
	return nil
}

func (l *EventLog) rotate() error {
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("close event log: %w", err)
	}
	l.f = nil
	for i := l.keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1))
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return fmt.Errorf("rotate event log: %w", err)
	}
	return l.open()
}

// Write appends e (TS is filled in when empty).
func (l *EventLog) Write(e Event) error {
	if e.TS == "" {
		e.TS = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	b, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode event: %w", err)
	}
	b = append(b, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		if err := l.open(); err != nil {
			return err
		}
	}
	if l.size > 0 && l.size+int64(len(b)) > l.maxBytes {
		if err := l.rotate(); err != nil {
			return err
		}
	}
	n, err := l.f.Write(b)
	l.size += int64(n)
	if err != nil {
		return fmt.Errorf("write event log: %w", err)
	}
	return nil
}

// Close closes the file.
func (l *EventLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
