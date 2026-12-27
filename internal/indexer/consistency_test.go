package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestIndexingConsistency_NormalAndModifiedFile(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, err := NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	v1 := []byte("package main\n\nfunc Compute() int { return 1 }\n")
	filePath := filepath.Join(rootDir, "calc.go")
	if err := os.WriteFile(filePath, v1, 0o600); err != nil {
		t.Fatalf("WriteFile(v1) error = %v", err)
	}

	embedder := &testEmbedderWithTracking{}
	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: embedder,
		Store:    store,
	}

	// 1. Normal file indexing operation.
	state1, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	info1, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat(v1) error = %v", err)
	}
	persisted1, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load(v1) error = %v", err)
	}
	for _, st := range []*IndexState{state1, persisted1} {
		meta := st.Manifest.Files["calc.go"]
		if meta.SHA256 != sha256Hex(v1) {
			t.Errorf("initial SHA256 = %q, want %q", meta.SHA256, sha256Hex(v1))
		}
		if meta.Size != info1.Size() || !meta.ModTime.Equal(info1.ModTime()) {
			t.Errorf("initial metadata = (%d, %v), want (%d, %v)", meta.Size, meta.ModTime, info1.Size(), info1.ModTime())
		}
		if len(st.Chunks) != 1 || !strings.Contains(string(v1), st.Chunks[0].Text) {
			t.Errorf("initial chunk does not match v1 contents: %+v", st.Chunks)
		}
	}

	// 2. Modified file indexing operation (different size and mtime).
	v2 := []byte("package main\n\nfunc Compute() int { return 200 }\nfunc Extra() {}\n")
	if err := os.WriteFile(filePath, v2, 0o600); err != nil {
		t.Fatalf("WriteFile(v2) error = %v", err)
	}
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(filePath, future, future); err != nil {
		t.Fatalf("Chtimes(v2) error = %v", err)
	}

	embedder.reset()
	state2, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("modified Index() error = %v", err)
	}
	info2, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat(v2) error = %v", err)
	}
	persisted2, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load(v2) error = %v", err)
	}
	for _, st := range []*IndexState{state2, persisted2} {
		meta := st.Manifest.Files["calc.go"]
		if meta.SHA256 != sha256Hex(v2) {
			t.Errorf("modified SHA256 = %q, want %q", meta.SHA256, sha256Hex(v2))
		}
		if meta.Size != info2.Size() || !meta.ModTime.Equal(info2.ModTime()) {
			t.Errorf("modified metadata = (%d, %v), want (%d, %v)", meta.Size, meta.ModTime, info2.Size(), info2.ModTime())
		}
		if len(st.Chunks) != 2 {
			t.Fatalf("modified chunks = %d, want 2", len(st.Chunks))
		}
		for _, chunk := range st.Chunks {
			if !strings.Contains(string(v2), chunk.Text) {
				t.Errorf("chunk text %q not found in v2 bytes", chunk.Text)
			}
		}
	}
	if embedder.callCount() != 2 {
		t.Errorf("Embed() calls = %d, want 2", embedder.callCount())
	}
}

func TestIndexingConsistency_EndToEndMutationBetweenDiscoveryAndProcessing(t *testing.T) {
	ctx := context.Background()

	t.Run("mutated between scan and detect stores new version consistently", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "service.go")

		v1 := []byte("package main\n\nfunc V1() {}\n")
		v2 := []byte("package main\n\nfunc V2UpdatedBody() int { return 2 }\n")
		if err := os.WriteFile(filePath, v1, 0o600); err != nil {
			t.Fatalf("WriteFile(v1) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
			hooks: &indexTestHooks{
				afterScan: func() {
					if err := os.WriteFile(filePath, v2, 0o600); err != nil {
						t.Errorf("afterScan WriteFile(v2) error = %v", err)
					}
					future := time.Now().Add(5 * time.Second)
					if err := os.Chtimes(filePath, future, future); err != nil {
						t.Errorf("afterScan Chtimes(v2) error = %v", err)
					}
				},
			},
		}

		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		v2Info, err := os.Stat(filePath)
		if err != nil {
			t.Fatalf("Stat(v2) error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		for _, st := range []*IndexState{state, persisted} {
			meta := st.Manifest.Files["service.go"]
			if meta.SHA256 != sha256Hex(v2) {
				t.Errorf("SHA256 = %q, want v2 hash %q", meta.SHA256, sha256Hex(v2))
			}
			if meta.Size != v2Info.Size() || !meta.ModTime.Equal(v2Info.ModTime()) {
				t.Errorf("metadata = (%d, %v), want v2 (%d, %v)", meta.Size, meta.ModTime, v2Info.Size(), v2Info.ModTime())
			}
			if len(st.Chunks) != 1 || st.Chunks[0].Name != "V2UpdatedBody" {
				t.Errorf("chunks = %+v, want [V2UpdatedBody]", st.Chunks)
			}
		}
	})

	t.Run("mutated between detect and parse keeps captured version consistent", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "service.go")

		v1 := []byte("package main\n\nfunc V1() {}\n")
		v2 := []byte("package main\n\nfunc V2UpdatedBody() int { return 2 }\n")
		v3 := []byte("package main\n\nfunc V3LaterOverwrite() string { return \"three\" }\n")
		if err := os.WriteFile(filePath, v1, 0o600); err != nil {
			t.Fatalf("WriteFile(v1) error = %v", err)
		}

		// Baseline index with v1.
		baseIdx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		if _, err := baseIdx.Index(ctx, rootDir); err != nil {
			t.Fatalf("baseline Index() error = %v", err)
		}

		// Write v2 before incremental Index runs so Detect reads and caches v2.
		if err := os.WriteFile(filePath, v2, 0o600); err != nil {
			t.Fatalf("WriteFile(v2) error = %v", err)
		}
		t2 := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, t2, t2); err != nil {
			t.Fatalf("Chtimes(v2) error = %v", err)
		}
		v2Info, err := os.Stat(filePath)
		if err != nil {
			t.Fatalf("Stat(v2) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
			hooks: &indexTestHooks{
				afterDetect: func() {
					// Overwrite disk with v3 after Detect cached v2.
					if err := os.WriteFile(filePath, v3, 0o600); err != nil {
						t.Errorf("afterDetect WriteFile(v3) error = %v", err)
					}
					t3 := time.Now().Add(15 * time.Second)
					if err := os.Chtimes(filePath, t3, t3); err != nil {
						t.Errorf("afterDetect Chtimes(v3) error = %v", err)
					}
				},
			},
		}

		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		for _, st := range []*IndexState{state, persisted} {
			meta := st.Manifest.Files["service.go"]
			if meta.SHA256 != sha256Hex(v2) {
				t.Errorf("SHA256 = %q, want captured v2 hash %q", meta.SHA256, sha256Hex(v2))
			}
			if meta.Size != v2Info.Size() || !meta.ModTime.Equal(v2Info.ModTime()) {
				t.Errorf("metadata = (%d, %v), want captured v2 (%d, %v)", meta.Size, meta.ModTime, v2Info.Size(), v2Info.ModTime())
			}
			if len(st.Chunks) != 1 || st.Chunks[0].Name != "V2UpdatedBody" {
				t.Errorf("chunks = %+v, want [V2UpdatedBody]", st.Chunks)
			}
		}
	})

	t.Run("empty file remains valid through cache and fresh read", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "empty.go")
		empty := []byte("package main\n")
		if err := os.WriteFile(filePath, empty, 0o600); err != nil {
			t.Fatalf("WriteFile(empty) error = %v", err)
		}
		// Ensure a truly 0-byte cached file can also be consumed without re-read via readFileSnapshot.
		zeroPath := filepath.Join(rootDir, "zero.bin")
		if err := os.WriteFile(zeroPath, nil, 0o600); err != nil {
			t.Fatalf("WriteFile(zero) error = %v", err)
		}
		data, size, _, err := readFileSnapshot(ctx, zeroPath, nil)
		if err != nil || size != 0 || len(data) != 0 {
			t.Fatalf("readFileSnapshot(zero) = (%v, %d, %v), want empty slice with size 0", data, size, err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		for _, st := range []*IndexState{state, persisted} {
			meta, ok := st.Manifest.Files["empty.go"]
			if !ok {
				t.Fatalf("empty.go missing from manifest")
			}
			if meta.SHA256 != sha256Hex(empty) {
				t.Errorf("empty.go SHA256 = %q, want %q", meta.SHA256, sha256Hex(empty))
			}
			if len(meta.ChunkIDs) != 0 {
				t.Errorf("empty.go ChunkIDs = %v, want empty", meta.ChunkIDs)
			}
		}
	})
}

func TestIndexingConsistency_SingleReadForModifiedFile(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, _ := NewFilesystemIndexStore(t.TempDir())

	unchangedPath := filepath.Join(rootDir, "unchanged.go")
	modifiedPath := filepath.Join(rootDir, "modified.go")
	addedPath := filepath.Join(rootDir, "added.go")

	if err := os.WriteFile(unchangedPath, []byte("package main\n\nfunc Keep() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(unchanged) error = %v", err)
	}
	if err := os.WriteFile(modifiedPath, []byte("package main\n\nfunc Old() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(modified v1) error = %v", err)
	}

	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: &testEmbedderWithTracking{},
		Store:    store,
	}
	if _, err := idx.Index(ctx, rootDir); err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}

	// Modify modified.go and add added.go.
	v2 := []byte("package main\n\nfunc Updated() int { return 99 }\n")
	if err := os.WriteFile(modifiedPath, v2, 0o600); err != nil {
		t.Fatalf("WriteFile(modified v2) error = %v", err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(modifiedPath, future, future); err != nil {
		t.Fatalf("Chtimes(modified v2) error = %v", err)
	}
	if err := os.WriteFile(addedPath, []byte("package main\n\nfunc Added() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(added) error = %v", err)
	}

	var mu sync.Mutex
	reads := make(map[string]int)
	idx.hooks = &indexTestHooks{
		onFileRead: func(fullPath string) {
			mu.Lock()
			reads[filepath.Base(fullPath)]++
			mu.Unlock()
		},
	}

	state, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("incremental Index() error = %v", err)
	}
	if reads["modified.go"] != 1 {
		t.Errorf("modified.go read count = %d, want exactly 1", reads["modified.go"])
	}
	if reads["added.go"] != 1 {
		t.Errorf("added.go read count = %d, want exactly 1", reads["added.go"])
	}
	if reads["unchanged.go"] != 0 {
		t.Errorf("unchanged.go read count = %d, want 0", reads["unchanged.go"])
	}
	if state.Manifest.Files["modified.go"].SHA256 != sha256Hex(v2) {
		t.Errorf("modified.go SHA256 mismatch")
	}
}

func TestIndexingConsistency_DisappearingReplacedAndTornFilesEndToEnd(t *testing.T) {
	ctx := context.Background()

	t.Run("added file disappearing after scan is omitted cleanly", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		keepPath := filepath.Join(rootDir, "keep.go")
		tempPath := filepath.Join(rootDir, "ephemeral.go")
		if err := os.WriteFile(keepPath, []byte("package main\n\nfunc Keep() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(keep) error = %v", err)
		}
		if err := os.WriteFile(tempPath, []byte("package main\n\nfunc Ephemeral() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(ephemeral) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
			hooks: &indexTestHooks{
				afterScan: func() {
					if err := os.Remove(tempPath); err != nil {
						t.Errorf("Remove(ephemeral) error = %v", err)
					}
				},
			},
		}

		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if state.Stats.FilesAdded != 1 {
			t.Errorf("FilesAdded = %d, want 1", state.Stats.FilesAdded)
		}
		for _, st := range []*IndexState{state, persisted} {
			if _, exists := st.Manifest.Files["ephemeral.go"]; exists {
				t.Errorf("ephemeral.go should not appear in manifest.Files")
			}
			if len(st.Documents) != 1 || st.Documents[0].Chunk.SourceFile != "keep.go" {
				t.Errorf("documents = %+v, want only keep.go", st.Documents)
			}
		}
	})

	t.Run("modified file disappearing after scan is deleted cleanly", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		keepPath := filepath.Join(rootDir, "keep.go")
		modPath := filepath.Join(rootDir, "mod.go")
		if err := os.WriteFile(keepPath, []byte("package main\n\nfunc Keep() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(keep) error = %v", err)
		}
		if err := os.WriteFile(modPath, []byte("package main\n\nfunc ModV1() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(mod v1) error = %v", err)
		}

		baseIdx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		if _, err := baseIdx.Index(ctx, rootDir); err != nil {
			t.Fatalf("baseline Index() error = %v", err)
		}

		// Update mod.go so Detect must hash it, then delete it in afterScan.
		if err := os.WriteFile(modPath, []byte("package main\n\nfunc ModV2() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(mod v2) error = %v", err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(modPath, future, future); err != nil {
			t.Fatalf("Chtimes(mod v2) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
			hooks: &indexTestHooks{
				afterScan: func() {
					if err := os.Remove(modPath); err != nil {
						t.Errorf("Remove(mod) error = %v", err)
					}
				},
			},
		}
		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		for _, st := range []*IndexState{state, persisted} {
			if _, exists := st.Manifest.Files["mod.go"]; exists {
				t.Errorf("deleted mod.go should not appear in manifest.Files")
			}
			if len(st.Documents) != 1 || st.Documents[0].Chunk.SourceFile != "keep.go" {
				t.Errorf("documents = %+v, want only keep.go", st.Documents)
			}
		}
	})

	t.Run("tracked file replaced by directory fails and preserves prior index", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "alpha.go")
		alphaV1 := []byte("package main\n\nfunc Alpha() {}\n")
		if err := os.WriteFile(filePath, alphaV1, 0o600); err != nil {
			t.Fatalf("WriteFile(alpha) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		initial, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("initial Index() error = %v", err)
		}

		// Force Detect to inspect alpha.go, then replace it with a directory after Scan.
		if err := os.WriteFile(filePath, []byte("package main\n\nfunc AlphaV2() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(alpha v2) error = %v", err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, future, future); err != nil {
			t.Fatalf("Chtimes(alpha v2) error = %v", err)
		}

		idx.hooks = &indexTestHooks{
			afterScan: func() {
				if err := os.Remove(filePath); err != nil {
					t.Errorf("Remove(alpha) error = %v", err)
				}
				if err := os.Mkdir(filePath, 0o755); err != nil {
					t.Errorf("Mkdir(alpha) error = %v", err)
				}
			},
		}

		if _, err := idx.Index(ctx, rootDir); err == nil {
			t.Fatal("expected error when tracked file is replaced by a directory, got nil")
		}

		loaded, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if loaded.Manifest.Files["alpha.go"].SHA256 != initial.Manifest.Files["alpha.go"].SHA256 {
			t.Errorf("persisted index altered after directory replacement failure")
		}
		if len(loaded.Documents) != 1 || loaded.Documents[0].Chunk.Name != "Alpha" {
			t.Errorf("unexpected documents after failure: %+v", loaded.Documents)
		}
	})

	t.Run("unreadable file returns error without committing incomplete entry", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("skipping chmod 000 readability test when running as root")
		}
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		goodPath := filepath.Join(rootDir, "good.go")
		badPath := filepath.Join(rootDir, "bad.go")

		if err := os.WriteFile(goodPath, []byte("package main\n\nfunc Good() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(good) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		if _, err := idx.Index(ctx, rootDir); err != nil {
			t.Fatalf("initial Index() error = %v", err)
		}

		if err := os.WriteFile(badPath, []byte("package main\n\nfunc Secret() {}\n"), 0o000); err != nil {
			t.Fatalf("WriteFile(bad) error = %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(badPath, 0o600) })

		if _, err := idx.Index(ctx, rootDir); err == nil {
			t.Fatal("expected error indexing unreadable file, got nil")
		}

		loaded, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() after failed Index() error = %v", err)
		}
		if _, exists := loaded.Manifest.Files["bad.go"]; exists {
			t.Errorf("unreadable file bad.go was committed to manifest")
		}
		if len(loaded.Documents) != 1 || loaded.Documents[0].Chunk.SourceFile != "good.go" {
			t.Errorf("previous index was corrupted: %+v", loaded.Documents)
		}
	})

	t.Run("torn read rejects inconsistent update and preserves prior index", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "torn.go")

		v1 := []byte("package main\n\nfunc V1() {}\n")
		if err := os.WriteFile(filePath, v1, 0o600); err != nil {
			t.Fatalf("WriteFile(v1) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Store:    store,
		}
		initial, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("initial Index() error = %v", err)
		}

		v2 := []byte("package main\n\nfunc V2() {}\n")
		if err := os.WriteFile(filePath, v2, 0o600); err != nil {
			t.Fatalf("WriteFile(v2) error = %v", err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, future, future); err != nil {
			t.Fatalf("Chtimes(v2) error = %v", err)
		}

		var mutated atomic.Bool
		idx.hooks = &indexTestHooks{
			beforeRestat: func(path string) {
				if path != filePath || !mutated.CompareAndSwap(false, true) {
					return
				}
				f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
				if openErr != nil {
					t.Errorf("OpenFile(append) error = %v", openErr)
					return
				}
				defer f.Close()
				if _, writeErr := f.WriteString("\nfunc AppendedMidRead() {}\n"); writeErr != nil {
					t.Errorf("WriteString(append) error = %v", writeErr)
				}
			},
		}

		_, err = idx.Index(ctx, rootDir)
		if err == nil || !strings.Contains(err.Error(), "changed while reading") {
			t.Fatalf("expected torn-read error, got %v", err)
		}

		loaded, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if loaded.Manifest.Files["torn.go"].SHA256 != initial.Manifest.Files["torn.go"].SHA256 {
			t.Errorf("persisted index altered after torn-read failure")
		}
		if len(loaded.Documents) != 1 || loaded.Documents[0].Chunk.Name != "V1" {
			t.Errorf("unexpected documents after torn-read failure: %+v", loaded.Documents)
		}
	})
}

type testBytesHasher struct {
	hashFileCalls  atomic.Int32
	hashBytesCalls atomic.Int32
}

func (h *testBytesHasher) HashFile(_ context.Context, _ string) (string, error) {
	h.hashFileCalls.Add(1)
	return "unexpected-hash-file", nil
}

func (h *testBytesHasher) HashBytes(data []byte) string {
	h.hashBytesCalls.Add(1)
	return sha256Hex(data)
}

type mutatingLegacyHasher struct {
	targetPath string
	newContent []byte
	mutated    atomic.Bool
}

func (h *mutatingLegacyHasher) HashFile(ctx context.Context, fullPath string) (string, error) {
	if fullPath == h.targetPath && h.mutated.CompareAndSwap(false, true) {
		if err := os.WriteFile(fullPath, h.newContent, 0o600); err != nil {
			return "", err
		}
		future := time.Now().Add(20 * time.Second)
		if err := os.Chtimes(fullPath, future, future); err != nil {
			return "", err
		}
	}
	return (&SHA256FileHasher{}).HashFile(ctx, fullPath)
}

func TestIndexingConsistency_CustomFileHasher(t *testing.T) {
	ctx := context.Background()

	t.Run("BytesHasher hashes captured bytes once without re-reading disk", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "custom.go")

		v1 := []byte("package main\n\nfunc V1() {}\n")
		v2 := []byte("package main\n\nfunc V2Custom() int { return 7 }\n")
		v3 := []byte("package main\n\nfunc V3AfterDetect() {}\n")
		if err := os.WriteFile(filePath, v1, 0o600); err != nil {
			t.Fatalf("WriteFile(v1) error = %v", err)
		}

		hasher := &testBytesHasher{}
		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Hasher:   hasher,
			Store:    store,
		}
		if _, err := idx.Index(ctx, rootDir); err != nil {
			t.Fatalf("initial Index() error = %v", err)
		}

		if err := os.WriteFile(filePath, v2, 0o600); err != nil {
			t.Fatalf("WriteFile(v2) error = %v", err)
		}
		t2 := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, t2, t2); err != nil {
			t.Fatalf("Chtimes(v2) error = %v", err)
		}
		v2Info, err := os.Stat(filePath)
		if err != nil {
			t.Fatalf("Stat(v2) error = %v", err)
		}

		hasher.hashBytesCalls.Store(0)
		var reads atomic.Int32
		idx.hooks = &indexTestHooks{
			onFileRead: func(path string) {
				if path == filePath {
					reads.Add(1)
				}
			},
			afterDetect: func() {
				if err := os.WriteFile(filePath, v3, 0o600); err != nil {
					t.Errorf("afterDetect WriteFile(v3) error = %v", err)
				}
			},
		}

		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("incremental Index() error = %v", err)
		}
		persisted, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if hasher.hashFileCalls.Load() != 0 {
			t.Errorf("HashFile called %d times on BytesHasher, want 0", hasher.hashFileCalls.Load())
		}
		if hasher.hashBytesCalls.Load() != 1 {
			t.Errorf("HashBytes called %d times during incremental update, want 1", hasher.hashBytesCalls.Load())
		}
		if reads.Load() != 1 {
			t.Errorf("file reads = %d, want 1", reads.Load())
		}
		wantDigest := sha256Hex(v2)
		if len(wantDigest) != 64 {
			t.Fatalf("expected 64-character SHA-256 hex digest, got %d chars", len(wantDigest))
		}
		for _, st := range []*IndexState{state, persisted} {
			meta := st.Manifest.Files["custom.go"]
			if meta.SHA256 != wantDigest {
				t.Errorf("SHA256 = %q, want %q", meta.SHA256, wantDigest)
			}
			if meta.Size != v2Info.Size() || !meta.ModTime.Equal(v2Info.ModTime()) {
				t.Errorf("metadata = (%d, %v), want v2 (%d, %v)", meta.Size, meta.ModTime, v2Info.Size(), v2Info.ModTime())
			}
			if len(st.Chunks) != 1 || st.Chunks[0].Name != "V2Custom" {
				t.Errorf("chunks = %+v, want [V2Custom]", st.Chunks)
			}
		}
	})

	t.Run("legacy FileHasher adjusts stats when file vanishes before HashFile", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		if err := os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("package main\n\nfunc Keep() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(keep) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(rootDir, "vanish.go"), []byte("package main\n\nfunc VanishA() {}\nfunc VanishB() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(vanish) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Hasher:   &vanishOnHashHasher{target: "vanish.go"},
			Store:    store,
		}
		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("Index() error = %v", err)
		}
		if state.Stats.FilesAdded != 1 || state.Stats.FilesParsed != 1 {
			t.Errorf("stats = %+v, want FilesAdded=1 FilesParsed=1", state.Stats)
		}
		if state.Stats.ChunksEmbedded != 1 || len(state.Documents) != 1 {
			t.Errorf("ChunksEmbedded=%d len(Documents)=%d, want 1 and 1", state.Stats.ChunksEmbedded, len(state.Documents))
		}
	})

	t.Run("legacy FileHasher rejects commit if file changes before HashFile", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "legacy.go")

		v1 := []byte("package main\n\nfunc LegacyV1() {}\n")
		v2 := []byte("package main\n\nfunc LegacyV2Changed() int { return 9 }\n")
		if err := os.WriteFile(filePath, v1, 0o600); err != nil {
			t.Fatalf("WriteFile(v1) error = %v", err)
		}

		idx := &IncrementalIndexer{
			Config:   DefaultIndexConfig(),
			Embedder: &testEmbedderWithTracking{},
			Hasher: &mutatingLegacyHasher{
				targetPath: filePath,
				newContent: v2,
			},
			Store: store,
		}

		_, err := idx.Index(ctx, rootDir)
		if err == nil || !strings.Contains(err.Error(), "changed before manifest hashing") {
			t.Fatalf("expected legacy hasher skew error, got %v", err)
		}
		if loaded, loadErr := idx.Load(ctx, rootDir); loadErr == nil {
			t.Fatalf("expected no committed index after skew error, got %+v", loaded)
		}
	})
}

func TestIndexingConsistency_UnchangedFilesAvoidReembedding(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, _ := NewFilesystemIndexStore(t.TempDir())

	srcA := []byte("package main\n\nfunc StableA() {}\n")
	srcB := []byte("package main\n\nfunc StableB() {}\n")
	pathA := filepath.Join(rootDir, "a.go")
	pathB := filepath.Join(rootDir, "b.go")
	if err := os.WriteFile(pathA, srcA, 0o600); err != nil {
		t.Fatalf("WriteFile(a.go) error = %v", err)
	}
	if err := os.WriteFile(pathB, srcB, 0o600); err != nil {
		t.Fatalf("WriteFile(b.go) error = %v", err)
	}

	embedder := &testEmbedderWithTracking{}
	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: embedder,
		Store:    store,
	}

	first, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	if embedder.callCount() != 2 {
		t.Fatalf("initial Embed() calls = %d, want 2", embedder.callCount())
	}

	// Fast path: untouched files must not be re-embedded.
	embedder.reset()
	second, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("unchanged Index() error = %v", err)
	}
	if embedder.callCount() != 0 || second.Stats.ChunksEmbedded != 0 || second.Stats.ChunksKept != 2 {
		t.Errorf("expected zero re-embeddings on untouched run, calls=%d stats=%+v", embedder.callCount(), second.Stats)
	}

	// Fallback path: advance mtime without changing content on a.go.
	touchedTime := time.Now().Add(30 * time.Second)
	if err := os.Chtimes(pathA, touchedTime, touchedTime); err != nil {
		t.Fatalf("Chtimes(a.go) error = %v", err)
	}
	touchedInfo, err := os.Stat(pathA)
	if err != nil {
		t.Fatalf("Stat(a.go) error = %v", err)
	}

	var touchReads atomic.Int32
	idx.hooks = &indexTestHooks{
		onFileRead: func(path string) {
			if path == pathA {
				touchReads.Add(1)
			}
		},
	}

	embedder.reset()
	third, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("touched Index() error = %v", err)
	}
	persisted, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if touchReads.Load() != 1 {
		t.Errorf("touched file reads = %d, want 1", touchReads.Load())
	}
	if embedder.callCount() != 0 || third.Stats.ChunksEmbedded != 0 || third.Stats.ChunksKept != 2 {
		t.Errorf("expected zero re-embeddings for touched identical file, calls=%d stats=%+v", embedder.callCount(), third.Stats)
	}
	for _, st := range []*IndexState{third, persisted} {
		metaA := st.Manifest.Files["a.go"]
		if metaA.SHA256 != first.Manifest.Files["a.go"].SHA256 || metaA.SHA256 != sha256Hex(srcA) {
			t.Errorf("a.go SHA256 mismatch after touch: %q vs %q", metaA.SHA256, sha256Hex(srcA))
		}
		if !metaA.ModTime.Equal(touchedInfo.ModTime()) || metaA.Size != touchedInfo.Size() {
			t.Errorf("a.go metadata not updated from read snapshot: (%d, %v) vs (%d, %v)", metaA.Size, metaA.ModTime, touchedInfo.Size(), touchedInfo.ModTime())
		}
	}
}
