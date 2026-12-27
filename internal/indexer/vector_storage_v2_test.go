package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestVectorStorageV2_Float32AndFloat64RoundTrip(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		dtype     uint8
		dtypeName string
		elemBytes int
		tol       float64
	}{
		{"default_float32", 0, "float32", 4, 1e-6},
		{"float32", vectorDTypeFloat32, "float32", 4, 1e-6},
		{"float64", vectorDTypeFloat64, "float64", 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := t.TempDir()
			const repoID = "vec_rt_repo"
			store := &FilesystemIndexStore{BaseDir: storeDir, vectorDType: tc.dtype}

			vec := []float64{0.123456789, -0.5, 0.75, 1.0}
			in := &PersistedIndex{
				Manifest: RepositoryManifest{
					SchemaVersion:          indexStorageVersionV1,
					RepositoryID:           repoID,
					IndexConfigFingerprint: "fp-vec",
					Files:                  map[string]ManifestFile{"a.go": {ChunkIDs: []int{1}}},
				},
				Documents: []CodeDocument{
					{Chunk: CodeChunk{ID: 1, SourceFile: "a.go", Name: "Foo"}, Embedding: append([]float64(nil), vec...)},
				},
			}
			if err := store.Commit(ctx, repoID, in); err != nil {
				t.Fatalf("Commit() error = %v", err)
			}
			// Input state must not be mutated.
			if in.Manifest.SchemaVersion != indexStorageVersionV1 {
				t.Fatalf("Commit() mutated caller manifest schema_version to %d", in.Manifest.SchemaVersion)
			}

			// Verify index.json omits inline embeddings and records v2 metadata.
			rawJSON, err := os.ReadFile(filepath.Join(storeDir, repoID, "index.json"))
			if err != nil {
				t.Fatalf("ReadFile(index.json) error = %v", err)
			}
			if strings.Contains(string(rawJSON), `"embedding"`) {
				t.Fatalf("v2 index.json must omit inline embedding field: %s", string(rawJSON))
			}

			loaded, err := store.Load(ctx, repoID)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if loaded.Manifest.SchemaVersion != indexStorageVersionV2 || loaded.Manifest.VectorDType != tc.dtypeName {
				t.Fatalf("unexpected v2 manifest: %+v", loaded.Manifest)
			}
			fi, err := os.Stat(filepath.Join(storeDir, repoID, loaded.Manifest.VectorFile))
			if err != nil {
				t.Fatalf("Stat(vector file) error = %v", err)
			}
			wantBytes := int64(vectorFileHeaderSize + len(vec)*tc.elemBytes)
			if fi.Size() != wantBytes {
				t.Fatalf("vector file size = %d, want %d", fi.Size(), wantBytes)
			}
			for i := range vec {
				if diff := math.Abs(loaded.Documents[0].Embedding[i] - vec[i]); diff > tc.tol {
					t.Fatalf("embedding[%d] diff=%g > tol=%g (got=%v want=%v)", i, diff, tc.tol, loaded.Documents[0].Embedding[i], vec[i])
				}
			}
		})
	}
}

func TestVectorStorageV2_V1MigrationAndInterruptedMigration(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\n\nfunc Hello() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	repoID, err := CanonicalRepositoryID(rootDir)
	if err != nil {
		t.Fatalf("CanonicalRepositoryID() error = %v", err)
	}
	cfg := DefaultIndexConfig()
	cfg.EmbeddingDimension = 4
	fp, err := cfg.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}

	// Manually write a legacy v1 index.json with inline float64 embeddings.
	repoDir := filepath.Join(storeDir, repoID)
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	srcInfo, err := os.Stat(filepath.Join(rootDir, "main.go"))
	if err != nil {
		t.Fatalf("Stat(main.go) error = %v", err)
	}
	srcBytes, _ := os.ReadFile(filepath.Join(rootDir, "main.go"))
	sha := (&SHA256FileHasher{}).HashBytes(srcBytes)
	v1 := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexStorageVersionV1,
			RepositoryID:           repoID,
			IndexConfigFingerprint: fp,
			Files: map[string]ManifestFile{
				"main.go": {
					SHA256:   sha,
					Size:     srcInfo.Size(),
					ModTime:  srcInfo.ModTime().UTC().Round(0),
					ChunkIDs: []int{1},
				},
			},
		},
		Documents: []CodeDocument{
			{
				Chunk:     CodeChunk{ID: 1, SourceFile: "main.go", StartLine: 3, EndLine: 3, Kind: ChunkKindFunction, Name: "Hello", Text: "func Hello() {}"},
				Embedding: []float64{0.5, 0.5, 0.5, 0.5},
			},
		},
	}
	v1Bytes, err := json.Marshal(v1)
	if err != nil {
		t.Fatalf("Marshal(v1) error = %v", err)
	}
	indexPath := filepath.Join(repoDir, "index.json")
	if err := os.WriteFile(indexPath, v1Bytes, 0o600); err != nil {
		t.Fatalf("WriteFile(v1 index.json) error = %v", err)
	}

	// 1. Interrupted migration: vector file commits, then index.json rename fails.
	//    Original v1 index.json must remain byte-for-byte intact and no orphan vector file left.
	failRenameStore := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			rename: func(oldPath, newPath string) error {
				if filepath.Base(newPath) == "index.json" {
					return errors.New("simulated manifest rename failure")
				}
				return os.Rename(oldPath, newPath)
			},
		},
	}
	emb := &countingFixedEmbedder{dim: 4}
	failIdx := &IncrementalIndexer{Config: cfg, Embedder: emb, Store: failRenameStore}
	if _, err := failIdx.Index(ctx, rootDir); err == nil {
		t.Fatal("expected migration commit failure when index.json rename fails")
	}
	if emb.calls != 0 {
		t.Fatalf("migration must not re-embed unchanged files, got %d embed calls", emb.calls)
	}
	afterFailBytes, _ := os.ReadFile(indexPath)
	if !bytes.Equal(v1Bytes, afterFailBytes) {
		t.Fatal("failed migration altered original v1 index.json")
	}
	leftoverVecs, _ := filepath.Glob(filepath.Join(repoDir, "vectors.*.bin"))
	if len(leftoverVecs) != 0 {
		t.Fatalf("failed migration left uncommitted vector files: %v", leftoverVecs)
	}

	// 2. Successful migration: upgrades v1 -> v2 with zero re-embedding.
	store := &FilesystemIndexStore{BaseDir: storeDir}
	okIdx := &IncrementalIndexer{Config: cfg, Embedder: emb, Store: store}
	migrated, err := okIdx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("migration Index() error = %v", err)
	}
	if emb.calls != 0 {
		t.Fatalf("v1 -> v2 migration re-embedded %d chunks, want 0", emb.calls)
	}
	if migrated.Manifest.SchemaVersion != indexStorageVersionV2 || migrated.Manifest.VectorFile == "" {
		t.Fatalf("expected migrated v2 manifest, got %+v", migrated.Manifest)
	}
	reloaded, err := okIdx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() migrated v2 index error = %v", err)
	}
	if len(reloaded.Documents) != 1 || reloaded.Documents[0].Embedding[0] != 0.5 {
		t.Fatalf("unexpected reloaded migrated document: %+v", reloaded.Documents)
	}
}

type countingFixedEmbedder struct {
	dim   int
	calls int
}

func (e *countingFixedEmbedder) Embed(string) ([]float64, error) {
	e.calls++
	v := make([]float64, e.dim)
	v[0] = 1
	return v, nil
}

func TestVectorStorageV2_CorruptionAndBoundsValidation(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	const repoID = "vec_corrupt_repo"
	store := &FilesystemIndexStore{BaseDir: storeDir}

	base := &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexStorageVersionV1,
			RepositoryID:           repoID,
			IndexConfigFingerprint: "fp-c",
			Files:                  map[string]ManifestFile{"a.go": {ChunkIDs: []int{1}}},
		},
		Documents: []CodeDocument{
			{Chunk: CodeChunk{ID: 1, SourceFile: "a.go", Name: "Foo"}, Embedding: []float64{1, 0, 0, 0}},
		},
	}
	if err := store.Commit(ctx, repoID, base); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	repoDir := filepath.Join(storeDir, repoID)
	indexPath := filepath.Join(repoDir, "index.json")
	origJSON, _ := os.ReadFile(indexPath)
	var origState PersistedIndex
	_ = json.Unmarshal(origJSON, &origState)
	vecPath := filepath.Join(repoDir, origState.Manifest.VectorFile)
	origVec, _ := os.ReadFile(vecPath)

	restore := func() {
		_ = os.Remove(vecPath)
		_ = os.WriteFile(vecPath, origVec, 0o600)
		_ = os.WriteFile(indexPath, origJSON, 0o600)
	}

	// 1. Unknown schema version fails closed.
	badVer := origState
	badVer.Manifest.SchemaVersion = 99
	b, _ := json.Marshal(badVer)
	_ = os.WriteFile(indexPath, b, 0o600)
	if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("unknown schema version error = %v, want ErrCorruptedIndex", err)
	}
	restore()

	// 2. Missing vector file fails closed.
	_ = os.Remove(vecPath)
	if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("missing vector file error = %v, want ErrCorruptedIndex", err)
	}
	restore()

	// 3. Truncated vector file fails closed.
	_ = os.WriteFile(vecPath, origVec[:len(origVec)-2], 0o600)
	if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("truncated vector file error = %v, want ErrCorruptedIndex", err)
	}
	restore()

	// 4. Bit-flipped vector file (SHA-256 mismatch) fails closed.
	flipped := append([]byte(nil), origVec...)
	flipped[len(flipped)-1] ^= 0xff
	_ = os.WriteFile(vecPath, flipped, 0o600)
	if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("bit-flipped vector file error = %v, want ErrCorruptedIndex", err)
	}
	restore()

	// 5. Swapped vector file (path traversal name) fails closed.
	badName := origState
	badName.Manifest.VectorFile = "../outside.bin"
	b, _ = json.Marshal(badName)
	_ = os.WriteFile(indexPath, b, 0o600)
	if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("traversal vector_file error = %v, want ErrCorruptedIndex", err)
	}
	restore()

	// 6. Symlink vector file fails closed.
	outside := filepath.Join(t.TempDir(), "real.bin")
	_ = os.WriteFile(outside, origVec, 0o600)
	_ = os.Remove(vecPath)
	if err := os.Symlink(outside, vecPath); err == nil {
		if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("symlink vector file error = %v, want ErrCorruptedIndex", err)
		}
	}
	restore()

	// 7. Oversized dimension/count rejected before allocation.
	if _, err := checkedVectorFileSize(maxVectorCount+1, 4, 4); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("expected ErrCorruptedIndex for oversized count, got %v", err)
	}
	if _, err := checkedVectorFileSize(1, maxVectorDimension+1, 4); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("expected ErrCorruptedIndex for oversized dim, got %v", err)
	}

	// 8. Empty v2 document set rejects any stray vector metadata.
	emptyCases := []struct {
		name   string
		mutate func(*RepositoryManifest)
	}{
		{"vector_file", func(m *RepositoryManifest) { m.VectorFile = "vectors.0123456789abcdef0123456789abcdef.bin" }},
		{"vector_sha256", func(m *RepositoryManifest) { m.VectorSHA256 = "00" }},
		{"vector_dtype", func(m *RepositoryManifest) { m.VectorDType = "float32" }},
		{"vector_dim", func(m *RepositoryManifest) { m.VectorDim = 4 }},
		{"vector_count", func(m *RepositoryManifest) { m.VectorCount = 1 }},
	}
	for _, tc := range emptyCases {
		empty := PersistedIndex{
			Manifest: RepositoryManifest{
				SchemaVersion:          indexStorageVersionV2,
				RepositoryID:           repoID,
				IndexConfigFingerprint: "fp-c",
				Files:                  map[string]ManifestFile{},
			},
			Documents: nil,
		}
		tc.mutate(&empty.Manifest)
		b, _ = json.Marshal(empty)
		_ = os.WriteFile(indexPath, b, 0o600)
		if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("empty v2 with stray %s error = %v, want ErrCorruptedIndex", tc.name, err)
		}
	}
	restore()

	// 9. Strict generation filename validation rejects non-32-hex names and
	//    GC must leave unrelated vectors.*.bin files untouched.
	for _, bad := range []string{
		"vectors.foo.bin",
		"vectors.backup.bin",
		"vectors.abc.bin",
		"vectors.0123456789ABCDEF0123456789ABCDEF.bin",  // uppercase hex
		"vectors.0123456789abcdef0123456789abcde.bin",   // 31 hex chars
		"vectors.0123456789abcdef0123456789abcdef0.bin", // 33 hex chars
	} {
		if isVectorFileName(bad) {
			t.Fatalf("isVectorFileName(%q) = true, want false", bad)
		}
		badManifest := origState
		badManifest.Manifest.VectorFile = bad
		b, _ = json.Marshal(badManifest)
		_ = os.WriteFile(indexPath, b, 0o600)
		if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Load() with invalid vector_file %q error = %v, want ErrCorruptedIndex", bad, err)
		}
	}
	restore()
	backupPath := filepath.Join(repoDir, "vectors.backup.bin")
	if err := os.WriteFile(backupPath, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("WriteFile(backup) error = %v", err)
	}
	if err := store.Commit(ctx, repoID, base); err != nil {
		t.Fatalf("Commit() with unrelated vectors.backup.bin error = %v", err)
	}
	if got, err := os.ReadFile(backupPath); err != nil || string(got) != "keep-me" {
		t.Fatalf("GC removed or altered unrelated file vectors.backup.bin: data=%q err=%v", got, err)
	}
	_ = os.Remove(backupPath)

	// 10. In-root symlink to another regular file inside repoDir must be rejected.
	loadedAfterBackup, err := store.Load(ctx, repoID)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	activeVecPath := filepath.Join(repoDir, loadedAfterBackup.Manifest.VectorFile)
	activeVecBytes, err := os.ReadFile(activeVecPath)
	if err != nil {
		t.Fatalf("ReadFile(activeVecPath) error = %v", err)
	}
	inRootTarget := filepath.Join(repoDir, "target.bin")
	if err := os.WriteFile(inRootTarget, activeVecBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(inRootTarget) error = %v", err)
	}
	_ = os.Remove(activeVecPath)
	if err := os.Symlink("target.bin", activeVecPath); err == nil {
		if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("in-root symlink vector file error = %v, want ErrCorruptedIndex", err)
		}
	}
	_ = os.Remove(activeVecPath)
	_ = os.Remove(inRootTarget)
	restore()

	// 11. Float32 encoding rejects finite float64 values that overflow float32.
	for _, overflow := range []float64{math.MaxFloat64, -math.MaxFloat64, 1e39, -1e39} {
		f32Store := &FilesystemIndexStore{BaseDir: t.TempDir(), vectorDType: vectorDTypeFloat32}
		overflowState := &PersistedIndex{
			Manifest: RepositoryManifest{
				SchemaVersion:          indexStorageVersionV1,
				RepositoryID:           repoID,
				IndexConfigFingerprint: "fp-c",
				Files:                  map[string]ManifestFile{"a.go": {ChunkIDs: []int{1}}},
			},
			Documents: []CodeDocument{
				{Chunk: CodeChunk{ID: 1, SourceFile: "a.go", Name: "Foo"}, Embedding: []float64{overflow, 0, 0, 0}},
			},
		}
		if err := f32Store.Commit(ctx, repoID, overflowState); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("float32 Commit(%g) error = %v, want ErrCorruptedIndex", overflow, err)
		}
	}

	// 12. SetVectorDType cleanly selects float64/float32 and rejects unknown values.
	selStore := &FilesystemIndexStore{BaseDir: t.TempDir()}
	if err := selStore.SetVectorDType("float64"); err != nil {
		t.Fatalf("SetVectorDType(float64) error = %v", err)
	}
	if selStore.effectiveVectorDType() != vectorDTypeFloat64 {
		t.Fatalf("expected float64 after SetVectorDType, got %d", selStore.effectiveVectorDType())
	}
	if err := selStore.SetVectorDType(""); err != nil {
		t.Fatalf("SetVectorDType('') error = %v", err)
	}
	if selStore.effectiveVectorDType() != vectorDTypeFloat32 {
		t.Fatalf("expected default float32 after reset, got %d", selStore.effectiveVectorDType())
	}
	if err := selStore.SetVectorDType("int8"); !errors.Is(err, ErrCorruptedIndex) {
		t.Fatalf("SetVectorDType(int8) error = %v, want ErrCorruptedIndex", err)
	}
}

func TestVectorStorageV2_ConcurrentReadersAndGC(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	const repoID = "vec_gc_repo"
	store := &FilesystemIndexStore{BaseDir: storeDir}

	makeState := func(val float64, name string) *PersistedIndex {
		return &PersistedIndex{
			Manifest: RepositoryManifest{
				SchemaVersion:          indexStorageVersionV1,
				RepositoryID:           repoID,
				IndexConfigFingerprint: "fp-gc",
				Files:                  map[string]ManifestFile{"a.go": {ChunkIDs: []int{1}}},
			},
			Documents: []CodeDocument{
				{Chunk: CodeChunk{ID: 1, SourceFile: "a.go", Name: name}, Embedding: []float64{val, 0, 0, 0}},
			},
		}
	}
	if err := store.Commit(ctx, repoID, makeState(1, "Init")); err != nil {
		t.Fatalf("initial Commit() error = %v", err)
	}

	const writers = 4
	const readers = 6
	const iters = 15
	errCh := make(chan error, (writers+readers)*iters)
	var wg sync.WaitGroup

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if err := store.Commit(ctx, repoID, makeState(float64(id*100+i+1), fmt.Sprintf("W%d_%d", id, i))); err != nil {
					errCh <- fmt.Errorf("writer %d iter %d: %w", id, i, err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters*2; i++ {
				got, err := store.Load(ctx, repoID)
				if err != nil {
					errCh <- fmt.Errorf("reader %d iter %d: %w", id, i, err)
					return
				}
				if got == nil || len(got.Documents) != 1 || len(got.Documents[0].Embedding) != 4 {
					errCh <- fmt.Errorf("reader %d iter %d: invalid state %+v", id, i, got)
					return
				}
			}
		}(r)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// After all commits finish, only the single active vector generation must remain.
	active, err := store.Load(ctx, repoID)
	if err != nil {
		t.Fatalf("final Load() error = %v", err)
	}
	vecFiles, _ := filepath.Glob(filepath.Join(storeDir, repoID, "vectors.*.bin"))
	if len(vecFiles) != 1 || filepath.Base(vecFiles[0]) != active.Manifest.VectorFile {
		t.Fatalf("expected only active vector file %q, got %v", active.Manifest.VectorFile, vecFiles)
	}
}
