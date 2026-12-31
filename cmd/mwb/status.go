package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	StateConnecting = "connecting"
	StateListening  = "listening"
	StateConnected  = "connected"
)

// RuntimeStatus is written atomically to $XDG_RUNTIME_DIR/mwb/status.json so
// desktop widgets and status tools can inspect live connection state without
// scraping logs.
type RuntimeStatus struct {
	State      string `json:"state"`
	Remote     string `json:"remote,omitempty"`
	Host       string `json:"host"`
	Edge       string `json:"edge"`
	Bidi       bool   `json:"bidi"`
	Cursor     string `json:"cursor,omitempty"`
	PID        int    `json:"pid"`
	RetryUntil string `json:"retry_until,omitempty"`
	UpdatedAt  string `json:"updated_at"`
}

type statusWriter struct {
	mu     sync.Mutex
	path   string
	status RuntimeStatus
}

func defaultStatusPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "mwb", "status.json")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("mwb-%d", os.Getuid()), "status.json")
}

func newStatusWriter(path, host, edge string, bidi bool) *statusWriter {
	if path == "" {
		path = defaultStatusPath()
	}
	return &statusWriter{
		path: path,
		status: RuntimeStatus{
			Host: host,
			Edge: edge,
			Bidi: bidi,
			PID:  os.Getpid(),
		},
	}
}

func (w *statusWriter) SetConnecting(retryUntil time.Time) {
	w.update(func(s *RuntimeStatus) {
		s.State = StateConnecting
		s.Remote = ""
		s.Cursor = "local"
		if !retryUntil.IsZero() {
			s.RetryUntil = retryUntil.Format(time.RFC3339)
		} else {
			s.RetryUntil = ""
		}
	})
}

func (w *statusWriter) SetListening() {
	w.update(func(s *RuntimeStatus) {
		s.State = StateListening
		s.Remote = ""
		s.Cursor = "local"
		s.RetryUntil = ""
	})
}

func (w *statusWriter) SetConnected(remote string) {
	w.update(func(s *RuntimeStatus) {
		s.State = StateConnected
		s.Remote = remote
		s.Cursor = "local"
		s.RetryUntil = ""
	})
}

func (w *statusWriter) SetCursorLocal(local bool) {
	w.update(func(s *RuntimeStatus) {
		if local {
			s.Cursor = "local"
		} else {
			s.Cursor = "remote"
		}
	})
}

func (w *statusWriter) Clear() {
	if w == nil || w.path == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = os.Remove(w.path)
}

func (w *statusWriter) update(fn func(*RuntimeStatus)) {
	if w == nil || w.path == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	fn(&w.status)
	w.status.UpdatedAt = time.Now().Format(time.RFC3339)

	data, err := json.Marshal(w.status)
	if err != nil {
		slog.Debug("marshal status failed", "err", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		slog.Debug("create status dir failed", "err", err)
		return
	}
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		slog.Debug("write status file failed", "err", err)
		return
	}
	if err := os.Rename(tmp, w.path); err != nil {
		slog.Debug("rename status file failed", "err", err)
		_ = os.Remove(tmp)
	}
}
