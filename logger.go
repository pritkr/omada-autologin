package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	logRotateAt  = 512 * 1024
	logKeepBytes = 256 * 1024
)

// Logger writes timestamped lines to a file and, when verbose, to stderr.
// A missing log path disables file logging (useful for one-off commands).
type Logger struct {
	mu      sync.Mutex
	file    *os.File
	verbose bool
	path    string
	size    int64
}

func newLogger(path string, verbose bool) (*Logger, error) {
	l := &Logger{verbose: verbose, path: path}
	if path == "" {
		return l, nil
	}
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	_ = rotateLog(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}
	_ = f.Chmod(0o600)
	l.file = f
	if info, err := f.Stat(); err == nil {
		l.size = info.Size()
	}
	return l, nil
}

func rotateLog(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= logRotateAt {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	keep := int64(logKeepBytes)
	if info.Size() < keep {
		keep = info.Size()
	}
	if _, err := f.Seek(info.Size()-keep, io.SeekStart); err != nil {
		return false
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, tail, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		return false
	}
	return true
}

func (l *Logger) Printf(format string, args ...any) {
	if l == nil {
		return
	}
	line := fmt.Sprintf("%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		if n, err := l.file.WriteString(line); err == nil {
			l.size += int64(n)
			if l.size > logRotateAt {
				l.rotateLocked()
			}
		}
	}
	if l.verbose {
		_, _ = os.Stderr.WriteString(line)
	}
}

// rotateLocked trims the log and reopens it. The caller holds l.mu. Reopening
// matters because rotateLog replaces the path with a new inode while the old
// descriptor would otherwise keep appending to the unlinked file.
func (l *Logger) rotateLocked() {
	if l.file == nil {
		return
	}
	_ = l.file.Close()
	l.file = nil
	rotated := rotateLog(l.path)
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		l.size = 0
		return
	}
	_ = f.Chmod(0o600)
	l.file = f
	if info, err := f.Stat(); err == nil {
		l.size = info.Size()
	} else {
		l.size = 0
	}
	if !rotated && l.size > logRotateAt {
		// Avoid retrying the rewrite on every line when it cannot succeed.
		l.size = 0
	}
}

func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.file.Close()
	l.file = nil
	return err
}

func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}
