//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

func TestToolsHardening_RejectsFIFOAndDirectoryWithoutBlocking(t *testing.T) {
	rootDir := t.TempDir()
	fifoPath := filepath.Join(rootDir, "pipe.go")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	dirPath := filepath.Join(rootDir, "subdir.go")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}

	tools := &CodePilotTools{
		repo: &retrieval.IndexedRepository{
			Root: rootDir,
			Manifest: indexer.RepositoryManifest{
				Files: map[string]indexer.ManifestFile{
					"pipe.go":   {SHA256: strings.Repeat("0", 64)},
					"subdir.go": {SHA256: strings.Repeat("1", 64)},
				},
			},
		},
	}

	done := make(chan error, 1)
	go func() {
		_, err := tools.ReadFile("pipe.go", 1, 5)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ReadFile(pipe.go) error = %v, want 'not a regular file'", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadFile(pipe.go) blocked on FIFO")
	}

	if _, err := tools.ReadFile("subdir.go", 1, 5); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("ReadFile(subdir.go) error = %v, want 'not a regular file'", err)
	}
}
