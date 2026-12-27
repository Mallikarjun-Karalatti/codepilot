package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestPersistenceG32_StaleTempDetectAndCleanup(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	const repoID = "stale_cleanup_repo"
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	store := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			now: func() time.Time { return now },
		},
	}

	// Missing repository directory returns empty slice cleanly.
	if got, err := store.DetectStaleTempFiles(ctx, repoID, 0); err != nil || len(got) != 0 {
		t.Fatalf("DetectStaleTempFiles(missing dir) = (%v, %v), want (empty, nil)", got, err)
	}

	// Negative minAge must fail explicitly in both Detect and Cleanup.
	if _, err := store.DetectStaleTempFiles(ctx, repoID, -time.Second); err == nil {
		t.Fatal("expected error for negative minAge in DetectStaleTempFiles")
	}
	if _, err := store.CleanupStaleTempFiles(ctx, repoID, -time.Second); err == nil {
		t.Fatal("expected error for negative minAge in CleanupStaleTempFiles")
	}

	// Commit a valid index first.
	valid := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexSchemaVersion,
			RepositoryID:           repoID,
			IndexConfigFingerprint: "fp-1",
			Files:                  map[string]ManifestFile{},
		},
		Documents: []CodeDocument{},
	}
	if err := store.Commit(ctx, repoID, valid); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	repoDir := filepath.Join(storeDir, repoID)

	oldTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-30 * time.Minute)

	writeWithTime := func(name string, mod time.Time) {
		t.Helper()
		p := filepath.Join(repoDir, name)
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", name, err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatalf("Chtimes(%s) error = %v", name, err)
		}
	}

	writeWithTime("index.json.old1.tmp", oldTime)
	writeWithTime("index.json.old2.tmp", oldTime)
	writeWithTime("index.json.fresh.tmp", freshTime)
	writeWithTime("unrelated.tmp", oldTime)
	if err := os.WriteFile(filepath.Join(repoDir, "index.lock"), []byte{}, 0o600); err != nil {
		t.Fatalf("WriteFile(index.lock) error = %v", err)
	}
	_ = os.Chtimes(filepath.Join(repoDir, "index.lock"), oldTime, oldTime)
	if err := os.Mkdir(filepath.Join(repoDir, "index.json.dir.tmp"), 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	_ = os.Chtimes(filepath.Join(repoDir, "index.json.dir.tmp"), oldTime, oldTime)
	target := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(target, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("WriteFile(target) error = %v", err)
	}
	_ = os.Chtimes(target, oldTime, oldTime)
	if err := os.Symlink(target, filepath.Join(repoDir, "index.json.link.tmp")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	// Detect is read-only and matches only regular stale temp files.
	detected, err := store.DetectStaleTempFiles(ctx, repoID, 0)
	if err != nil {
		t.Fatalf("DetectStaleTempFiles() error = %v", err)
	}
	wantStale := []string{"index.json.old1.tmp", "index.json.old2.tmp"}
	if !reflect.DeepEqual(detected, wantStale) {
		t.Fatalf("detected = %v, want %v", detected, wantStale)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "index.json.old1.tmp")); err != nil {
		t.Fatalf("DetectStaleTempFiles removed file unexpectedly: %v", err)
	}

	// Load() must remain read-only and leave stale temp files on disk.
	if _, err := store.Load(ctx, repoID); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "index.json.old1.tmp")); err != nil {
		t.Fatalf("Load() modified stale temp file: %v", err)
	}

	// Explicit cleanup removes only stale regular index.json.*.tmp files.
	removed, err := store.CleanupStaleTempFiles(ctx, repoID, 0)
	if err != nil {
		t.Fatalf("CleanupStaleTempFiles() error = %v", err)
	}
	if !reflect.DeepEqual(removed, wantStale) {
		t.Fatalf("removed = %v, want %v", removed, wantStale)
	}
	for _, mustExist := range []string{
		"index.json",
		"index.lock",
		"index.json.fresh.tmp",
		"unrelated.tmp",
		"index.json.dir.tmp",
		"index.json.link.tmp",
	} {
		if _, err := os.Lstat(filepath.Join(repoDir, mustExist)); err != nil {
			t.Errorf("expected %q to be preserved, lstat error = %v", mustExist, err)
		}
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("symlink target was touched: %v", err)
	}
}

func TestPersistenceG32_CommitCleanupBestEffortAndNoDeadlock(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	const repoID = "commit_cleanup_repo"
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	repoDir := filepath.Join(storeDir, repoID)
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	stalePath := filepath.Join(repoDir, "index.json.orphan.tmp")
	if err := os.WriteFile(stalePath, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("WriteFile(stale) error = %v", err)
	}
	oldTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(stalePath, oldTime, oldTime)

	freshPath := filepath.Join(repoDir, "index.json.active.tmp")
	if err := os.WriteFile(freshPath, []byte("active"), 0o600); err != nil {
		t.Fatalf("WriteFile(fresh) error = %v", err)
	}
	freshTime := now.Add(-10 * time.Minute)
	_ = os.Chtimes(freshPath, freshTime, freshTime)

	v1 := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexSchemaVersion,
			RepositoryID:           repoID,
			IndexConfigFingerprint: "fp-v1",
			Files:                  map[string]ManifestFile{},
		},
		Documents: []CodeDocument{},
	}

	// 1. Successful commit cleans up stale temp file without deadlocking and keeps fresh one.
	storeOK := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			now: func() time.Time { return now },
		},
	}
	if err := storeOK.Commit(ctx, repoID, v1); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale temp file to be removed after successful commit, err = %v", err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("expected fresh temp file to survive commit cleanup, err = %v", err)
	}

	// 2. Successful commit followed by cleanup failure must still succeed.
	if err := os.WriteFile(stalePath, []byte("orphan-2"), 0o600); err != nil {
		t.Fatalf("WriteFile(stale2) error = %v", err)
	}
	_ = os.Chtimes(stalePath, oldTime, oldTime)
	v2 := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexSchemaVersion,
			RepositoryID:           repoID,
			IndexConfigFingerprint: "fp-v2",
			Files:                  map[string]ManifestFile{},
		},
		Documents: []CodeDocument{},
	}
	storeCleanupErr := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			now: func() time.Time { return now },
			remove: func(path string) error {
				return errors.New("simulated cleanup permission denied")
			},
		},
	}
	if err := storeCleanupErr.Commit(ctx, repoID, v2); err != nil {
		t.Fatalf("Commit() must succeed even when best-effort stale cleanup fails, got: %v", err)
	}
	loaded, err := storeOK.Load(ctx, repoID)
	if err != nil || loaded.Manifest.IndexConfigFingerprint != "fp-v2" {
		t.Fatalf("expected v2 persisted after cleanup failure, got (%+v, %v)", loaded, err)
	}

	// 3. Failed commit (write error) must fail and preserve v2 byte-for-byte.
	indexPath := filepath.Join(repoDir, "index.json")
	beforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile(index.json) error = %v", err)
	}
	storeWriteErr := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			now: func() time.Time { return now },
			write: func(f *os.File, data []byte) (int, error) {
				return 0, errors.New("simulated disk full")
			},
		},
	}
	if err := storeWriteErr.Commit(ctx, repoID, v1); err == nil {
		t.Fatal("expected Commit() to fail on write error")
	}
	afterBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile(index.json) after failed commit error = %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("failed commit modified previously valid index.json")
	}
}

func TestPersistenceG32_LoadConfigMismatchAndEmbeddingValidation(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\n\nfunc Hello() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	baseCfg := DefaultIndexConfig()
	baseIdx := &IncrementalIndexer{
		Config:   baseCfg,
		Embedder: &testEmbedderWithTracking{},
		Store:    store,
	}
	if _, err := baseIdx.Index(ctx, rootDir); err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}

	cases := []struct {
		name   string
		mutate func(c *IndexConfig)
	}{
		{"embedding model", func(c *IndexConfig) { c.EmbeddingModel = "other-model" }},
		{"embedding dimension", func(c *IndexConfig) { c.EmbeddingDimension = 1536 }},
		{"chunker version", func(c *IndexConfig) { c.ChunkerVersion = "go-ast-v2" }},
		{"include tests", func(c *IndexConfig) { c.IncludeTests = true }},
		{"excluded directories", func(c *IndexConfig) { c.ExcludedDirectories = append(c.ExcludedDirectories, "generated") }},
	}

	for _, tc := range cases {
		t.Run("mismatch_"+tc.name, func(t *testing.T) {
			cfg := baseCfg
			cfg.ExcludedDirectories = append([]string(nil), baseCfg.ExcludedDirectories...)
			tc.mutate(&cfg)
			idx := &IncrementalIndexer{Config: cfg, Store: store}
			if _, err := idx.Load(ctx, rootDir); !errors.Is(err, ErrIndexConfigMismatch) {
				t.Fatalf("Load() error = %v, want ErrIndexConfigMismatch", err)
			}
		})
	}

	// Failed full reindex on config change must preserve the previously valid index.
	repoID, err := CanonicalRepositoryID(rootDir)
	if err != nil {
		t.Fatalf("CanonicalRepositoryID() error = %v", err)
	}
	indexPath := filepath.Join(storeDir, repoID, "index.json")
	beforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	failCfg := baseCfg
	failCfg.EmbeddingModel = "new-model"
	failIdx := &IncrementalIndexer{
		Config:   failCfg,
		Embedder: g32FailingEmbedder{err: errors.New("simulated embed failure")},
		Store:    store,
	}
	if _, err := failIdx.Index(ctx, rootDir); err == nil {
		t.Fatal("expected full reindex failure when embedder fails")
	}
	afterBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("failed full reindex altered previously valid index.json")
	}
	if _, err := baseIdx.Load(ctx, rootDir); err != nil {
		t.Fatalf("original index should still load after failed full reindex: %v", err)
	}

	// Explicit Index() with matching embedder succeeds via FullReindex.
	okNewCfg := baseCfg
	okNewCfg.EmbeddingModel = "new-model"
	okNewIdx := &IncrementalIndexer{
		Config:   okNewCfg,
		Embedder: &testEmbedderWithTracking{},
		Store:    store,
	}
	if _, err := okNewIdx.Index(ctx, rootDir); err != nil {
		t.Fatalf("explicit reindex with new config failed: %v", err)
	}
	if _, err := okNewIdx.Load(ctx, rootDir); err != nil {
		t.Fatalf("Load() with new matching config failed: %v", err)
	}

	// Tampered v1 inline embedding vector length rejected as ErrCorruptedIndex on Load().
	persisted, err := store.Load(ctx, repoID)
	if err != nil {
		t.Fatalf("store.Load() error = %v", err)
	}
	persisted.Manifest.SchemaVersion = indexStorageVersionV1
	persisted.Manifest.VectorFile = ""
	persisted.Manifest.VectorSHA256 = ""
	persisted.Manifest.VectorDType = ""
	persisted.Manifest.VectorDim = 0
	persisted.Manifest.VectorCount = 0
	persisted.Documents[0].Embedding = []float64{0.1, 0.2}
	raw, err := json.Marshal(persisted)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if err := os.WriteFile(indexPath, raw, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := okNewIdx.Load(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("Load() with wrong v1 vector length error = %v, want ErrCorruptedIndex", err)
	}

	// Non-finite embedding value rejected as ErrCorruptedIndex on Load().
	fp, err := okNewCfg.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	nanVec := make([]float64, okNewCfg.EmbeddingDimension)
	nanVec[0] = math.NaN()
	nanIdx := &IncrementalIndexer{
		Config: okNewCfg,
		Store: g32StaticStore{
			state: &PersistedIndex{
				Manifest: RepositoryManifest{
					SchemaVersion:          indexSchemaVersion,
					RepositoryID:           repoID,
					IndexConfigFingerprint: fp,
					Files:                  map[string]ManifestFile{"main.go": {ChunkIDs: []int{1}}},
				},
				Documents: []CodeDocument{
					{Chunk: CodeChunk{ID: 1, Name: "Hello", SourceFile: "main.go"}, Embedding: nanVec},
				},
			},
		},
	}
	if _, err := nanIdx.Load(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("Load() with NaN embedding error = %v, want ErrCorruptedIndex", err)
	}
}

type g32FailingEmbedder struct {
	err error
}

func (e g32FailingEmbedder) Embed(string) ([]float64, error) {
	return nil, e.err
}

type g32StaticStore struct {
	state *PersistedIndex
}

func (s g32StaticStore) Load(context.Context, string) (*PersistedIndex, error) {
	return s.state, nil
}

func (s g32StaticStore) Commit(context.Context, string, *PersistedIndex) error {
	return nil
}
