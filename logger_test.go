package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoggerRotatesWhileRunning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.log")
	l, err := newLogger(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	line := strings.Repeat("x", 256)
	for i := 0; i < 5000; i++ {
		l.Printf("%s", line)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("log is empty")
	}
	if info.Size() > logRotateAt {
		t.Fatalf("log size = %d, want <= %d", info.Size(), logRotateAt)
	}
}
