package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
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
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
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
	meta1 := state1.Manifest.Files["calc.go"]
	if meta1.SHA256 != sha256Hex(v1) {
		t.Errorf("initial SHA256 = %q, want %q", meta1.SHA256, sha256Hex(v1))
	}
	if meta1.Size != info1.Size() || !meta1.ModTime.Equal(info1.ModTime()) {
		t.Errorf("initial metadata = (%d, %v), want (%d, %v)", meta1.Size, meta1.ModTime, info1.Size(), info1.ModTime())
	}
	if len(state1.Chunks) != 1 || !strings.Contains(string(v1), state1.Chunks[0].Text) {
		t.Errorf("initial chunk does not match v1 contents: %+v", state1.Chunks)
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
	meta2 := state2.Manifest.Files["calc.go"]
	if meta2.SHA256 != sha256Hex(v2) {
		t.Errorf("modified SHA256 = %q, want %q", meta2.SHA256, sha256Hex(v2))
	}
	if meta2.Size != info2.Size() || !meta2.ModTime.Equal(info2.ModTime()) {
		t.Errorf("modified metadata = (%d, %v), want (%d, %v)", meta2.Size, meta2.ModTime, info2.Size(), info2.ModTime())
	}
	if len(state2.Chunks) != 2 {
		t.Fatalf("modified chunks = %d, want 2", len(state2.Chunks))
	}
	for _, chunk := range state2.Chunks {
		if !strings.Contains(string(v2), chunk.Text) {
			t.Errorf("chunk text %q not found in v2 bytes", chunk.Text)
		}
	}
	if embedder.callCount() != 2 {
		t.Errorf("Embed() calls = %d, want 2", embedder.callCount())
	}
}

func TestIndexingConsistency_FileChangesBetweenDiscoveryAndProcessing(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "service.go")

	v1 := []byte("package main\n\nfunc V1() {}\n")
	v2 := []byte("package main\n\nfunc V2UpdatedBody() int { return 2 }\n")
	v3 := []byte("package main\n\nfunc V3CompletelyDifferent() string { return \"three\" }\n")

	if err := os.WriteFile(filePath, v1, 0o600); err != nil {
		t.Fatalf("WriteFile(v1) error = %v", err)
	}
	v1Info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat(v1) error = %v", err)
	}

	// Simulate Scan discovering v1 while file advances to v2 before Detect reads it.
	if err := os.WriteFile(filePath, v2, 0o600); err != nil {
		t.Fatalf("WriteFile(v2) error = %v", err)
	}
	t2 := v1Info.ModTime().Add(5 * time.Second)
	if err := os.Chtimes(filePath, t2, t2); err != nil {
		t.Fatalf("Chtimes(v2) error = %v", err)
	}
	v2Info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat(v2) error = %v", err)
	}

	preRead := &snapshotCacheHasher{entries: make(map[string]cachedFileRead)}
	prevManifest := &RepositoryManifest{
		SchemaVersion:          indexSchemaVersion,
		RepositoryID:           "repo-consistency",
		IndexConfigFingerprint: "fp-1",
		Files: map[string]ManifestFile{
			"service.go": {
				SHA256:  sha256Hex(v1),
				Size:    v1Info.Size(),
				ModTime: v1Info.ModTime().Add(-1 * time.Second), // force hash check in Detect
			},
		},
	}

	// Stale discovery snapshot reflects v1 size/mtime.
	staleSnapshots := []FileSnapshot{{
		Path:    "service.go",
		Size:    v1Info.Size(),
		ModTime: v1Info.ModTime(),
	}}

	cs, err := (&ChangeDetector{Hasher: preRead, RootDir: rootDir}).Detect(
		ctx,
		prevManifest,
		"repo-consistency",
		"fp-1",
		staleSnapshots,
	)
	if err != nil {
		t.Fatalf("Detect() error = %v", err)
	}
	if len(cs.Modified) != 1 || cs.Modified[0] != "service.go" {
		t.Fatalf("expected service.go to be modified, got %+v", cs)
	}

	cached, ok := preRead.entries[filePath]
	if !ok {
		t.Fatalf("expected cached bytes for %q after Detect", filePath)
	}
	if cached.sha256 != sha256Hex(v2) {
		t.Errorf("cached SHA256 = %q, want v2 hash %q", cached.sha256, sha256Hex(v2))
	}
	if cached.size != v2Info.Size() || !cached.modTime.Equal(v2Info.ModTime()) {
		t.Errorf("cached metadata = (%d, %v), want v2 (%d, %v)", cached.size, cached.modTime, v2Info.Size(), v2Info.ModTime())
	}

	// Overwrite disk with v3 after Detect; parsing cached bytes must still correspond to v2.
	if err := os.WriteFile(filePath, v3, 0o600); err != nil {
		t.Fatalf("WriteFile(v3) error = %v", err)
	}
	chunks, err := (&CodeChunker{}).Chunk("service.go", string(cached.data))
	if err != nil {
		t.Fatalf("Chunk() error = %v", err)
	}
	if len(chunks) != 1 || chunks[0].Name != "V2UpdatedBody" {
		t.Fatalf("expected chunk from cached v2 bytes, got %+v", chunks)
	}
	if !strings.Contains(string(cached.data), chunks[0].Text) {
		t.Errorf("chunk text %q does not come from hashed v2 bytes", chunks[0].Text)
	}
}

func TestIndexingConsistency_UnreadableAndMissingFilesDoNotCreateIncompleteEntries(t *testing.T) {
	ctx := context.Background()

	t.Run("directory replacing file fails without altering previous index", func(t *testing.T) {
		rootDir := t.TempDir()
		store, _ := NewFilesystemIndexStore(t.TempDir())
		filePath := filepath.Join(rootDir, "alpha.go")
		if err := os.WriteFile(filePath, []byte("package main\n\nfunc Alpha() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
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

		// Replace a tracked file with a readable directory containing a .go file?
		// Better: test readFileSnapshot directly on a directory and test chmod 000 on a file.
		subDir := filepath.Join(rootDir, "dir_as_file.go")
		if err := os.Mkdir(subDir, 0o755); err != nil {
			t.Fatalf("Mkdir() error = %v", err)
		}
		if _, _, _, err := readFileSnapshot(ctx, subDir); err == nil {
			t.Fatal("readFileSnapshot() on directory error = nil, want error")
		}

		// Verify previous valid index remains intact.
		loaded, err := idx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if loaded.Manifest.Files["alpha.go"].SHA256 != initial.Manifest.Files["alpha.go"].SHA256 {
			t.Errorf("previous index altered unexpectedly")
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

	t.Run("missing file during detect is classified as deleted cleanly", func(t *testing.T) {
		preRead := &snapshotCacheHasher{entries: make(map[string]cachedFileRead)}
		prevManifest := &RepositoryManifest{
			SchemaVersion:          indexSchemaVersion,
			RepositoryID:           "repo-missing",
			IndexConfigFingerprint: "fp-1",
			Files: map[string]ManifestFile{
				"gone.go": {SHA256: "old", Size: 10, ModTime: time.Now().Add(-time.Minute)},
			},
		}
		cs, err := (&ChangeDetector{Hasher: preRead, RootDir: t.TempDir()}).Detect(
			ctx,
			prevManifest,
			"repo-missing",
			"fp-1",
			[]FileSnapshot{{Path: "gone.go", Size: 10, ModTime: time.Now()}},
		)
		if err != nil {
			t.Fatalf("Detect() error = %v", err)
		}
		if len(cs.Deleted) != 1 || cs.Deleted[0] != "gone.go" {
			t.Fatalf("expected gone.go in Deleted, got %+v", cs)
		}
		if len(preRead.entries) != 0 {
			t.Fatalf("expected no cached entry for missing file, got %d", len(preRead.entries))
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

	embedder.reset()
	third, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("touched Index() error = %v", err)
	}
	if embedder.callCount() != 0 || third.Stats.ChunksEmbedded != 0 || third.Stats.ChunksKept != 2 {
		t.Errorf("expected zero re-embeddings for touched identical file, calls=%d stats=%+v", embedder.callCount(), third.Stats)
	}
	metaA := third.Manifest.Files["a.go"]
	if metaA.SHA256 != first.Manifest.Files["a.go"].SHA256 || metaA.SHA256 != sha256Hex(srcA) {
		t.Errorf("a.go SHA256 mismatch after touch: %q vs %q", metaA.SHA256, sha256Hex(srcA))
	}
	if !metaA.ModTime.Equal(touchedInfo.ModTime()) || metaA.Size != touchedInfo.Size() {
		t.Errorf("a.go metadata not updated from read snapshot: (%d, %v) vs (%d, %v)", metaA.Size, metaA.ModTime, touchedInfo.Size(), touchedInfo.ModTime())
	}
}
