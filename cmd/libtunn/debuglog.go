// Rolling file logger for embedded app diagnostics (`cmd/libtunn`).
// Kept out of export.go (no import "C") so it can be unit-tested directly
// with `go test`.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/link/dial"
)

const (
	defaultDebugLogMaxBytes = 512 * 1024 // 512 KiB per file
	defaultDebugLogMaxFiles = 3          // debug.log, debug.1.log, debug.2.log
)

// rollingDebugLog writes timestamped diagnostic lines to a bounded set of
// rotated files (<dir>/debug.log, debug.1.log, ..., debug.<maxFiles-1>.log).
// When disabled, writes are a lock-free atomic check and no files are opened.
type rollingDebugLog struct {
	enabledFlag atomic.Bool

	mu       sync.Mutex
	dir      string
	enabled  bool
	file     *os.File
	curSize  int64
	maxBytes int64
	maxFiles int
	now      func() time.Time
}

func newRollingDebugLog(maxBytes int64, maxFiles int) *rollingDebugLog {
	if maxBytes <= 0 {
		maxBytes = defaultDebugLogMaxBytes
	}
	if maxFiles <= 0 {
		maxFiles = defaultDebugLogMaxFiles
	}
	return &rollingDebugLog{
		maxBytes: maxBytes,
		maxFiles: maxFiles,
		now:      time.Now,
	}
}

func (l *rollingDebugLog) nowFn() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *rollingDebugLog) logPath(index int) string {
	if index == 0 {
		return filepath.Join(l.dir, "debug.log")
	}
	return filepath.Join(l.dir, fmt.Sprintf("debug.%d.log", index))
}

func (l *rollingDebugLog) configure(dir string, enabled bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
		l.curSize = 0
	}

	if dir != "" {
		l.dir = dir
	}

	if !enabled {
		l.enabled = false
		l.enabledFlag.Store(false)
		dial.SetDebug(false)
		return nil
	}

	if dir == "" {
		l.enabled = false
		l.enabledFlag.Store(false)
		dial.SetDebug(false)
		return errors.New("debug log: directory is required when enabled")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		l.enabled = false
		l.enabledFlag.Store(false)
		dial.SetDebug(false)
		return fmt.Errorf("debug log: create dir: %w", err)
	}

	// Open debug.log lazily on the first writeLine so enabling or clearing
	// never leaves an empty 0-byte file on disk.
	l.enabled = true
	l.enabledFlag.Store(true)
	dial.SetDebug(true)
	return nil
}

func (l *rollingDebugLog) openActiveLocked() error {
	if l.file != nil {
		return nil
	}
	if l.dir == "" {
		return errors.New("debug log: no directory configured")
	}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.logPath(0), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.file = f
	l.curSize = st.Size()
	return nil
}

func (l *rollingDebugLog) writeLine(target, line string) {
	if !l.enabledFlag.Load() {
		return
	}

	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "tunn.sh: ")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.enabled {
		return
	}
	if l.file == nil {
		if err := l.openActiveLocked(); err != nil {
			return
		}
	}

	formatted := fmt.Sprintf("%s [%s] %s\n", l.nowFn().Format("15:04:05.000"), target, trimmed)
	if l.curSize > 0 && l.curSize+int64(len(formatted)) > l.maxBytes {
		if err := l.rotateLocked(); err != nil {
			return
		}
	}

	n, err := l.file.WriteString(formatted)
	if n > 0 {
		l.curSize += int64(n)
	}
	_ = err
}

func (l *rollingDebugLog) rotateLocked() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}

	if l.maxFiles > 1 {
		_ = os.Remove(l.logPath(l.maxFiles - 1))
		for i := l.maxFiles - 2; i >= 0; i-- {
			_ = os.Rename(l.logPath(i), l.logPath(i+1))
		}
	}

	f, err := os.OpenFile(l.logPath(0), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		l.curSize = 0
		return err
	}
	l.file = f
	l.curSize = 0
	return nil
}

func (l *rollingDebugLog) clear() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	l.curSize = 0

	if l.dir != "" {
		for i := 0; i < l.maxFiles; i++ {
			if err := os.Remove(l.logPath(i)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("debug log: remove %s: %w", filepath.Base(l.logPath(i)), err)
			}
		}
	}
	return nil
}

func (l *rollingDebugLog) writerFor(target string) io.Writer {
	return &debugLogWriter{log: l, target: target}
}

type debugLogWriter struct {
	log    *rollingDebugLog
	target string
}

func (w *debugLogWriter) Enabled() bool {
	return w.log.enabledFlag.Load()
}

func (w *debugLogWriter) Write(p []byte) (int, error) {
	if !w.log.enabledFlag.Load() || len(p) == 0 {
		return len(p), nil
	}
	for _, line := range strings.Split(string(p), "\n") {
		w.log.writeLine(w.target, line)
	}
	return len(p), nil
}

var appDebugLog = newRollingDebugLog(defaultDebugLogMaxBytes, defaultDebugLogMaxFiles)

func debugLogConfigure(dir string, enabled bool) string {
	if err := appDebugLog.configure(dir, enabled); err != nil {
		return errorJSON(err)
	}
	return okJSON()
}

func debugLogClear() string {
	if err := appDebugLog.clear(); err != nil {
		return errorJSON(err)
	}
	return okJSON()
}
