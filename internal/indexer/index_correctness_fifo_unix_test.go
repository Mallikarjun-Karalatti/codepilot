//go:build unix

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIndexCorrectnessG33_FIFOSkippedWithoutBlocking(t *testing.T) {
	rootDir := t.TempDir()
	fifoPath := filepath.Join(rootDir, "pipe.go")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "normal.go"), []byte("package main\n\nfunc Normal() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	scanner := &RepositoryScanner{Options: DefaultScannerOptions()}
	snaps, err := scanner.Scan(ctx, rootDir)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(snaps) != 1 || snaps[0].Path != "normal.go" {
		t.Fatalf("expected only normal.go (FIFO skipped), got %+v", snaps)
	}

	rootFS, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot() error = %v", err)
	}
	defer rootFS.Close()

	_, _, _, err = readFileSnapshotInRoot(ctx, rootFS, "pipe.go", fifoPath, nil)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readFileSnapshotInRoot(FIFO) error = %v, want 'not a regular file'", err)
	}
}
