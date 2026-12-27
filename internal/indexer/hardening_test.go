package indexer

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFilesystemIndexStore_ValidateRepositoryID(t *testing.T) {
	ctx := context.Background()
	store, err := NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	invalidIDs := []string{"", ".", "..", "../escape", "a/b", `a\b`, "bad\x00id"}
	for _, id := range invalidIDs {
		if _, err := store.Load(ctx, id); err == nil {
			t.Errorf("Load(%q) error = nil, want validation error", id)
		}
		if err := store.Commit(ctx, id, &PersistedIndex{}); err == nil {
			t.Errorf("Commit(%q) error = nil, want validation error", id)
		}
		if _, err := store.LockRepository(ctx, id); err == nil {
			t.Errorf("LockRepository(%q) error = nil, want validation error", id)
		}
	}
}

func TestFilesystemIndexStore_CorruptionValidationMatrix(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	repoID, err := CanonicalRepositoryID(rootDir)
	if err != nil {
		t.Fatalf("CanonicalRepositoryID() error = %v", err)
	}

	cases := []struct {
		name    string
		payload string
	}{
		{"empty file", ""},
		{"whitespace only", "   \n\t  "},
		{"null payload", "null"},
		{"empty object", "{}"},
		{"invalid json", "{corrupted"},
		{"zero schema version", `{"manifest":{"schema_version":0,"repository_id":"` + repoID + `"},"documents":[]}`},
		{"unsupported schema version", `{"manifest":{"schema_version":99,"repository_id":"` + repoID + `"},"documents":[]}`},
		{"empty repository id", `{"manifest":{"schema_version":1,"repository_id":""},"documents":[]}`},
		{"mismatched repository id", `{"manifest":{"schema_version":1,"repository_id":"other-repo"},"documents":[]}`},
		{"invalid chunk id zero", `{"manifest":{"schema_version":1,"repository_id":"` + repoID + `"},"documents":[{"chunk":{"id":0}}]}`},
		{"duplicate chunk ids", `{"manifest":{"schema_version":1,"repository_id":"` + repoID + `"},"documents":[{"chunk":{"id":1,"name":"A"}},{"chunk":{"id":1,"name":"B"}}]}`},
		{"missing manifest chunk id", `{"manifest":{"schema_version":1,"repository_id":"` + repoID + `","files":{"a.go":{"sha256":"abc","chunk_ids":[42]}}},"documents":[]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := t.TempDir()
			store, _ := NewFilesystemIndexStore(storeDir)
			repoDir := filepath.Join(storeDir, repoID)
			if err := os.MkdirAll(repoDir, 0o700); err != nil {
				t.Fatalf("MkdirAll() error = %v", err)
			}
			if err := os.WriteFile(filepath.Join(repoDir, "index.json"), []byte(tc.payload), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
				t.Errorf("store.Load() error = %v, want ErrCorruptedIndex", err)
			}

			idx := &IncrementalIndexer{
				Config:   DefaultIndexConfig(),
				Embedder: &testEmbedderWithTracking{},
				Store:    store,
			}
			if _, err := idx.Load(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
				t.Errorf("indexer.Load() error = %v, want ErrCorruptedIndex", err)
			}
			if _, err := idx.Index(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
				t.Errorf("indexer.Index() error = %v, want ErrCorruptedIndex", err)
			}
		})
	}
}

func TestFilesystemIndexStore_CommitFailureCleansUpTempFile(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	store, _ := NewFilesystemIndexStore(storeDir)
	repoID := "rename_fail_repo"

	// Place a directory at index.json so os.Rename fails.
	finalPath := filepath.Join(storeDir, repoID, "index.json")
	if err := os.MkdirAll(finalPath, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	state := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion: indexSchemaVersion,
			RepositoryID:  repoID,
		},
		Documents: []CodeDocument{{Chunk: CodeChunk{ID: 1, Name: "A"}}},
	}

	err := store.Commit(ctx, repoID, state)
	if err == nil {
		t.Fatal("Commit() error = nil, want rename failure")
	}

	matches, globErr := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
	if globErr != nil {
		t.Fatalf("Glob() error = %v", globErr)
	}
	if len(matches) != 0 {
		t.Errorf("leftover temp files after failed Commit(): %v", matches)
	}
}

func TestFilesystemIndexStore_StaleTempFileIgnoredOnLoad(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	store, _ := NewFilesystemIndexStore(storeDir)
	repoID := "stale_tmp_repo"

	state := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion: indexSchemaVersion,
			RepositoryID:  repoID,
		},
		Documents: []CodeDocument{{Chunk: CodeChunk{ID: 1, Name: "Stable"}, Embedding: []float64{1, 0, 0, 0}}},
	}
	if err := store.Commit(ctx, repoID, state); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	for _, name := range []string{"index.json.tmp", "index.json.12345.tmp"} {
		path := filepath.Join(storeDir, repoID, name)
		if err := os.WriteFile(path, []byte("{partial write"), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v", name, err)
		}
	}

	loaded, err := store.Load(ctx, repoID)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(loaded.Documents) != 1 || loaded.Documents[0].Chunk.Name != "Stable" {
		t.Errorf("unexpected loaded state: %+v", loaded)
	}
}

func TestFilesystemIndexStore_ConcurrentCommitsAndLoads(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	repoID := "concurrent_store_repo"

	const writers = 6
	const iters = 15
	var wg sync.WaitGroup
	errCh := make(chan error, writers*2)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			store, err := NewFilesystemIndexStore(storeDir)
			if err != nil {
				errCh <- err
				return
			}
			for i := 0; i < iters; i++ {
				state := &PersistedIndex{
					Manifest: RepositoryManifest{
						SchemaVersion: indexSchemaVersion,
						RepositoryID:  repoID,
						Files: map[string]ManifestFile{
							"main.go": {
								SHA256:   fmt.Sprintf("digest-%d-%d", id, i),
								ChunkIDs: []int{1},
							},
						},
					},
					Documents: []CodeDocument{
						{Chunk: CodeChunk{ID: 1, SourceFile: "main.go", Name: fmt.Sprintf("Fn_%d_%d", id, i)}, Embedding: []float64{1, 0, 0, 0}},
					},
				}
				if err := store.Commit(ctx, repoID, state); err != nil {
					errCh <- fmt.Errorf("writer %d iter %d commit: %w", id, i, err)
					return
				}
			}
		}(w)

		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			store, err := NewFilesystemIndexStore(storeDir)
			if err != nil {
				errCh <- err
				return
			}
			for i := 0; i < iters; i++ {
				loaded, err := store.Load(ctx, repoID)
				if err != nil {
					errCh <- fmt.Errorf("reader %d iter %d load: %w", id, i, err)
					return
				}
				if loaded != nil && len(loaded.Documents) != 1 {
					errCh <- fmt.Errorf("reader %d iter %d saw %d docs, want 1", id, i, len(loaded.Documents))
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	matches, _ := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
	if len(matches) != 0 {
		t.Errorf("leftover temp files after concurrent commits: %v", matches)
	}
}

func TestIncrementalIndexer_ConcurrentIndexCalls(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	for i := 0; i < 4; i++ {
		path := filepath.Join(rootDir, fmt.Sprintf("file_%d.go", i))
		content := fmt.Sprintf("package main\n\nfunc Fn%d() {}\n", i)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	storeDir := t.TempDir()
	const workers = 4
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store, _ := NewFilesystemIndexStore(storeDir)
			idx := &IncrementalIndexer{
				Config:   DefaultIndexConfig(),
				Embedder: &testEmbedderWithTracking{},
				Store:    store,
			}
			state, err := idx.Index(ctx, rootDir)
			if err != nil {
				errCh <- err
				return
			}
			if len(state.Chunks) != 4 {
				errCh <- fmt.Errorf("chunks = %d, want 4", len(state.Chunks))
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	store, _ := NewFilesystemIndexStore(storeDir)
	idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Store: store}
	loaded, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() without embedder error = %v", err)
	}
	if len(loaded.Chunks) != 4 {
		t.Fatalf("loaded chunks = %d, want 4", len(loaded.Chunks))
	}
}

type countingIndexStore struct {
	inner   IndexStore
	commits atomic.Int32
}

func (s *countingIndexStore) Load(ctx context.Context, repositoryID string) (*PersistedIndex, error) {
	return s.inner.Load(ctx, repositoryID)
}

func (s *countingIndexStore) Commit(ctx context.Context, repositoryID string, state *PersistedIndex) error {
	s.commits.Add(1)
	return s.inner.Commit(ctx, repositoryID, state)
}

func TestIncrementalIndexer_ZeroChunkFileTrackedAndZeroWorkSkipsCommit(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(rootDir, "types_only.go"), []byte("package main\n\ntype Alias string\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\n\nfunc Main() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	baseStore, _ := NewFilesystemIndexStore(t.TempDir())
	store := &countingIndexStore{inner: baseStore}
	embedder := &testEmbedderWithTracking{}
	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: embedder,
		Store:    store,
	}

	// Run 1: both files tracked in manifest even though types_only.go has 0 chunks.
	first, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("first Index() error = %v", err)
	}
	if len(first.Manifest.Files) != 2 {
		t.Fatalf("manifest files = %d, want 2 (including zero-chunk file)", len(first.Manifest.Files))
	}
	if _, ok := first.Manifest.Files["types_only.go"]; !ok {
		t.Fatalf("types_only.go missing from manifest.Files")
	}
	if store.commits.Load() != 1 {
		t.Fatalf("commits after run 1 = %d, want 1", store.commits.Load())
	}

	// Run 2: zero-work run must report 0 added, 0 parsed, 0 embedded, and skip Commit.
	embedder.reset()
	second, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("second Index() error = %v", err)
	}
	if second.Stats.FilesAdded != 0 || second.Stats.FilesParsed != 0 || second.Stats.ChunksEmbedded != 0 {
		t.Errorf("expected zero work on run 2, got stats %+v", second.Stats)
	}
	if second.Stats.FilesUnchanged != 2 {
		t.Errorf("FilesUnchanged = %d, want 2", second.Stats.FilesUnchanged)
	}
	if store.commits.Load() != 1 {
		t.Errorf("commits after zero-work run = %d, want 1", store.commits.Load())
	}

	// Touch main.go (advance mtime, same content) -> no re-embed, updates manifest mtime.
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(filepath.Join(rootDir, "main.go"), future, future); err != nil {
		t.Fatalf("Chtimes() error = %v", err)
	}
	embedder.reset()
	third, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("third Index() error = %v", err)
	}
	if third.Stats.ChunksEmbedded != 0 || third.Stats.FilesUnchanged != 2 {
		t.Errorf("touched file should remain unchanged without re-embedding: %+v", third.Stats)
	}
	if !third.Manifest.Files["main.go"].ModTime.Equal(future) {
		t.Errorf("manifest ModTime not updated for touched file")
	}
	if store.commits.Load() != 2 {
		t.Errorf("commits after mtime refresh = %d, want 2", store.commits.Load())
	}
}

type vanishOnHashHasher struct {
	target string
}

func (h *vanishOnHashHasher) HashFile(_ context.Context, fullPath string) (string, error) {
	if filepath.Base(fullPath) == h.target {
		return "", os.ErrNotExist
	}
	return "dummy-hash", nil
}

func TestIncrementalIndexer_VanishedFileBeforeCustomHashLeavesNoOrphans(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("package main\n\nfunc Keep() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "vanish.go"), []byte("package main\n\nfunc Vanish() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	store, _ := NewFilesystemIndexStore(t.TempDir())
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
	if len(state.Documents) != 1 || state.Documents[0].Chunk.SourceFile != "keep.go" {
		t.Fatalf("expected only keep.go chunk with no orphans, got %+v", state.Documents)
	}
	if _, exists := state.Manifest.Files["vanish.go"]; exists {
		t.Fatalf("vanish.go should not be recorded in manifest.Files")
	}
}

type ctxAwareTestEmbedder struct {
	started chan struct{}
	once    sync.Once
}

func (e *ctxAwareTestEmbedder) Embed(string) ([]float64, error) {
	return nil, errors.New("unexpected non-context Embed call")
}

func (e *ctxAwareTestEmbedder) EmbedContext(ctx context.Context, _ string) ([]float64, error) {
	e.once.Do(func() { close(e.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestIncrementalIndexer_ContextEmbedderCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("package main\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	store, _ := NewFilesystemIndexStore(t.TempDir())
	emb := &ctxAwareTestEmbedder{started: make(chan struct{})}
	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: emb,
		Store:    store,
	}

	done := make(chan error, 1)
	go func() {
		_, err := idx.Index(ctx, rootDir)
		done <- err
	}()

	<-emb.started
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Index() did not cancel promptly via ContextEmbedder")
	}
}

func TestRepositoryScanner_NestedExcludedDirectoriesAndEmptyEntries(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	files := map[string]string{
		"main.go":              "package main",
		"internal/gen/skip.go": "package gen",
		"other/gen/keep.go":    "package gen",
		"internal/keep/ok.go":  "package keep",
	}
	for rel, content := range files {
		full := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	cfg := DefaultIndexConfig()
	cfg.ExcludedDirectories = []string{"", "   ", ".", "./", "internal/gen"}
	excluded := cfg.normalizedExcluded()
	for _, entry := range excluded {
		if entry == "" || entry == "." {
			t.Fatalf("normalizedExcluded() unexpectedly contained %q: %v", entry, excluded)
		}
	}

	scanner := &RepositoryScanner{Options: cfg.ScannerOptions()}
	snaps, err := scanner.Scan(ctx, rootDir)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	got := make([]string, len(snaps))
	for i, s := range snaps {
		got[i] = s.Path
	}
	want := []string{"internal/keep/ok.go", "main.go", "other/gen/keep.go"}
	if len(got) != len(want) {
		t.Fatalf("got paths %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got paths %v, want %v", got, want)
		}
	}
}

func TestRepositoryScanner_SymlinkUsesTargetMetadata(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	rootDir := t.TempDir()

	// In-repository symlink must succeed and report target metadata.
	inRepoContent := "package main\n\nfunc SymlinkedFunctionWithLongBody() int { return 42 }\n"
	inRepoTarget := filepath.Join(rootDir, "real.go")
	if err := os.WriteFile(inRepoTarget, []byte(inRepoContent), 0o600); err != nil {
		t.Fatalf("WriteFile(inRepoTarget) error = %v", err)
	}
	inRepoLink := filepath.Join(rootDir, "link.go")
	if err := os.Symlink("real.go", inRepoLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Escaping symlink pointing outside rootDir must be rejected/excluded.
	outsideFile := filepath.Join(outsideDir, "secret.go")
	if err := os.WriteFile(outsideFile, []byte("package main\n\nfunc Secret() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(outsideFile) error = %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "escape.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	scanner := &RepositoryScanner{Options: DefaultScannerOptions()}
	snaps, err := scanner.Scan(ctx, rootDir)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected only real.go and in-repo link.go (escaping symlink excluded), got %+v", snaps)
	}
	var foundLink bool
	for _, s := range snaps {
		if s.Path == "escape.go" {
			t.Fatalf("escaping symlink entered scan results: %+v", snaps)
		}
		if s.Path == "link.go" {
			foundLink = true
			if s.Size != int64(len(inRepoContent)) {
				t.Fatalf("in-repo symlink size = %d, want target size %d", s.Size, len(inRepoContent))
			}
		}
	}
	if !foundLink {
		t.Fatalf("expected in-repo symlink link.go in results, got %+v", snaps)
	}
}

func TestIndexConfig_WorkerBoundsAndDefaults(t *testing.T) {
	cfg := IndexConfig{
		EmbedWorkers: -1,
		ParseWorkers: -1,
	}
	if got := cfg.EffectiveEmbedWorkers(); got != 4 {
		t.Errorf("EffectiveEmbedWorkers(-1) = %d, want 4", got)
	}
	if got := cfg.EffectiveParseWorkers(); got < 1 || got > maxParseWorkers {
		t.Errorf("EffectiveParseWorkers(-1) = %d, want [1, %d]", got, maxParseWorkers)
	}

	cfg.EmbedWorkers = 500
	cfg.ParseWorkers = 500
	if got := cfg.EffectiveEmbedWorkers(); got != maxEmbedWorkers {
		t.Errorf("EffectiveEmbedWorkers(500) = %d, want %d", got, maxEmbedWorkers)
	}
	if got := cfg.EffectiveParseWorkers(); got != maxParseWorkers {
		t.Errorf("EffectiveParseWorkers(500) = %d, want %d", got, maxParseWorkers)
	}

	cfg.SchemaVersion = 0
	cfg.ChunkerVersion = ""
	fp1, err := cfg.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	cfg.SchemaVersion = indexSchemaVersion
	cfg.ChunkerVersion = chunkerVersion
	fp2, err := cfg.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	if fp1 != fp2 {
		t.Errorf("defaulted fingerprint mismatch: %s vs %s", fp1, fp2)
	}

	if dir, err := DefaultCodePilotCacheDir(); err != nil || dir == "" {
		t.Errorf("DefaultCodePilotCacheDir() = (%q, %v), want non-empty dir", dir, err)
	}
}

func TestManifestDiff_FingerprintMismatchOnEmptyFilesAndCtxCancel(t *testing.T) {
	ctx := context.Background()
	detector := &ChangeDetector{Hasher: &SHA256FileHasher{}}

	prev := &RepositoryManifest{
		SchemaVersion:          indexSchemaVersion,
		RepositoryID:           "repo-1",
		IndexConfigFingerprint: "old-fp",
		Files:                  map[string]ManifestFile{},
	}
	cs, err := detector.Detect(ctx, prev, "repo-1", "new-fp", []FileSnapshot{{Path: "a.go"}})
	if err != nil {
		t.Fatalf("Detect() error = %v", err)
	}
	if !cs.FullReindex {
		t.Errorf("expected FullReindex = true on fingerprint mismatch even with empty prev.Files")
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := (&SHA256FileHasher{}).HashFile(cancelledCtx, "unused.go"); !errors.Is(err, context.Canceled) {
		t.Errorf("HashFile() on cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := detector.Detect(cancelledCtx, nil, "repo-1", "fp", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("Detect() on cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestModels_CosineSimilaritySearchAndReceivers(t *testing.T) {
	if _, err := CosineSimilarity([]float64{1}, []float64{1, 2}); err == nil {
		t.Error("expected mismatch length error")
	}
	if _, err := CosineSimilarity([]float64{0, 0}, []float64{1, 0}); err == nil {
		t.Error("expected zero vector error")
	}
	score, err := CosineSimilarity([]float64{1, 0}, []float64{1, 0})
	if err != nil || score < 0.9999 {
		t.Errorf("CosineSimilarity identical = (%v, %v), want ~1.0", score, err)
	}

	var nilEngine *CodeSearchEngine
	if err := nilEngine.Add(nil); err == nil {
		t.Error("expected nil engine Add error")
	}

	engine := &CodeSearchEngine{
		Embedder: &codeChunkTestEmbedder{
			embeddings: map[string][]float64{
				"q": {1, 0},
				"a": {0, 1},
				"b": {1, 0},
			},
		},
	}
	if err := engine.Add([]CodeChunk{{ID: 1, Text: "a", Name: "A"}, {ID: 2, Text: "b", Name: "B"}}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	results, err := engine.Search("q", 1)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(results) != 1 || results[0].Chunk.Name != "B" {
		t.Errorf("Search() = %+v, want [B]", results)
	}
	if _, err := engine.Search("q", 0); err == nil {
		t.Error("expected limit error")
	}

	recvCases := []struct {
		expr string
		want string
	}{
		{"S", "S"},
		{"*S", "S"},
		{"Box[T]", "Box"},
		{"Map[K, V]", "Map"},
		{"(*S)", "S"},
	}
	for _, tc := range recvCases {
		got, err := ReceiverTypeName(&ast.Field{Type: mustParseReceiverType(t, tc.expr)})
		if err != nil || got != tc.want {
			t.Errorf("ReceiverTypeName(%q) = (%q, %v), want (%q, nil)", tc.expr, got, err, tc.want)
		}
	}
	if _, err := ReceiverTypeName(nil); err == nil {
		t.Error("expected nil receiver error")
	}
	if _, err := ReceiverTypeName(&ast.Field{Type: mustParseReceiverType(t, "struct{}")}); err == nil {
		t.Error("expected unsupported receiver error")
	}
}
