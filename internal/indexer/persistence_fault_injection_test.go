package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var errSimulatedCrash = errors.New("simulated process interruption")

func newFaultTestRepo(t *testing.T, source string) (rootDir, repoID, storeDir string, initial *IndexState) {
	t.Helper()
	ctx := context.Background()
	rootDir = t.TempDir()
	storeDir = t.TempDir()
	repoID, err := CanonicalRepositoryID(rootDir)
	if err != nil {
		t.Fatalf("CanonicalRepositoryID() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "app.go"), []byte(source), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	idx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: &testEmbedderWithTracking{},
		Store:    store,
	}
	initial, err = idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	return rootDir, repoID, storeDir, initial
}

func assertValidReloadedState(t *testing.T, storeDir, rootDir, wantFuncName string) {
	t.Helper()
	ctx := context.Background()
	freshStore := &FilesystemIndexStore{BaseDir: storeDir}
	freshIdx := &IncrementalIndexer{
		Config: DefaultIndexConfig(),
		Store:  freshStore,
	}
	loaded, err := freshIdx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("fresh Load() error = %v", err)
	}
	if len(loaded.Documents) != 1 || loaded.Documents[0].Chunk.Name != wantFuncName {
		t.Fatalf("reloaded documents = %+v, want [%s]", loaded.Documents, wantFuncName)
	}
	assertManifestMatchesDocuments(t, loaded)
}

func updateRepoFile(t *testing.T, rootDir, content string) {
	t.Helper()
	path := filepath.Join(rootDir, "app.go")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatalf("Chtimes() error = %v", err)
	}
}

func TestPersistenceFaultInjection_AllScenarios(t *testing.T) {
	ctx := context.Background()
	const v1Source = "package main\n\nfunc VersionOne() {}\n"
	const v2Source = "package main\n\nfunc VersionTwo() {}\n"

	// Scenario 1: Interruption before temporary file is fully written.
	t.Run("1_interrupt_before_temp_write_completes", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		updateRepoFile(t, rootDir, v2Source)

		// 1a. Injected partial write failure during Index.
		faultStore := &FilesystemIndexStore{
			BaseDir: storeDir,
			ops: &storeOps{
				write: func(f *os.File, data []byte) (int, error) {
					_, _ = f.Write(data[:len(data)/3])
					return len(data) / 3, errSimulatedCrash
				},
			},
		}
		faultIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: faultStore}
		if _, err := faultIdx.Index(ctx, rootDir); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("expected errSimulatedCrash, got %v", err)
		}

		// 1b. Also simulate SIGKILL leaving the truncated temp file behind (bypassing defer cleanup).
		repoDir := filepath.Join(storeDir, repoID)
		if err := os.WriteFile(filepath.Join(repoDir, "index.json.sigkill1.tmp"), []byte(`{"manifest":{"schema`), 0o600); err != nil {
			t.Fatalf("WriteFile(sigkill tmp) error = %v", err)
		}

		// Expected: prior valid v1 index survives and truncated temp is ignored.
		assertValidReloadedState(t, storeDir, rootDir, "VersionOne")

		// Subsequent clean Index recovers to v2.
		cleanIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: &FilesystemIndexStore{BaseDir: storeDir}}
		if _, err := cleanIdx.Index(ctx, rootDir); err != nil {
			t.Fatalf("recovery Index() error = %v", err)
		}
		assertValidReloadedState(t, storeDir, rootDir, "VersionTwo")
	})

	// Scenario 2: Interruption after writing full payload but before Sync.
	t.Run("2_interrupt_after_write_before_sync", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		updateRepoFile(t, rootDir, v2Source)

		var wroteAll bool
		faultStore := &FilesystemIndexStore{
			BaseDir: storeDir,
			ops: &storeOps{
				write: func(f *os.File, data []byte) (int, error) {
					wroteAll = true
					return f.Write(data)
				},
				sync: func(_ *os.File) error {
					return errSimulatedCrash
				},
			},
		}
		faultIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: faultStore}
		if _, err := faultIdx.Index(ctx, rootDir); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("expected errSimulatedCrash, got %v", err)
		}
		if !wroteAll {
			t.Fatal("expected write to complete before injected sync crash")
		}

		// Simulate SIGKILL leaving an un-synced complete temp file alongside v1 index.json.
		v2Bytes, _ := json.Marshal(samplePersistedIndex(repoID, "UnsyncedV2"))
		if err := os.WriteFile(filepath.Join(storeDir, repoID, "index.json.unsynced.tmp"), v2Bytes, 0o600); err != nil {
			t.Fatalf("WriteFile(unsynced tmp) error = %v", err)
		}

		// Expected: prior valid v1 index remains active; un-synced temp file is never accepted.
		assertValidReloadedState(t, storeDir, rootDir, "VersionOne")
	})

	// Scenario 3: Interruption after Sync completes but before Rename.
	t.Run("3_interrupt_after_sync_before_rename", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		updateRepoFile(t, rootDir, v2Source)

		var synced bool
		faultStore := &FilesystemIndexStore{
			BaseDir: storeDir,
			ops: &storeOps{
				sync: func(f *os.File) error {
					synced = true
					return f.Sync()
				},
				rename: func(_, _ string) error {
					return errSimulatedCrash
				},
			},
		}
		faultIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: faultStore}
		if _, err := faultIdx.Index(ctx, rootDir); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("expected errSimulatedCrash, got %v", err)
		}
		if !synced {
			t.Fatal("expected sync to complete before injected rename crash")
		}

		// Also simulate SIGKILL leaving the synced temp file on disk before Rename ran.
		v2Bytes, _ := json.Marshal(samplePersistedIndex(repoID, "PreRenameV2"))
		if err := os.WriteFile(filepath.Join(storeDir, repoID, "index.json.prerename.tmp"), v2Bytes, 0o600); err != nil {
			t.Fatalf("WriteFile(prerename tmp) error = %v", err)
		}

		// Expected: prior valid v1 index remains active.
		assertValidReloadedState(t, storeDir, rootDir, "VersionOne")
	})

	// Scenario 4: Interruption immediately after Rename (before directory Sync completes).
	t.Run("4_interrupt_immediately_after_rename", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		updateRepoFile(t, rootDir, v2Source)

		var renamedManifest bool
		faultStore := &FilesystemIndexStore{
			BaseDir: storeDir,
			ops: &storeOps{
				rename: func(oldPath, newPath string) error {
					if filepath.Base(newPath) == "index.json" {
						renamedManifest = true
					}
					return os.Rename(oldPath, newPath)
				},
				syncDir: func(_ string) error {
					if renamedManifest {
						return errSimulatedCrash
					}
					return nil
				},
			},
		}
		faultIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: faultStore}
		if _, err := faultIdx.Index(ctx, rootDir); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("expected errSimulatedCrash, got %v", err)
		}
		if !renamedManifest {
			t.Fatal("expected manifest rename to complete before injected syncDir crash")
		}

		// Expected: v2 index.json is complete and valid (write+sync+close+rename completed), zero temp files left.
		assertValidReloadedState(t, storeDir, rootDir, "VersionTwo")
		matches, _ := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
		if len(matches) != 0 {
			t.Fatalf("leftover temp files after rename: %v", matches)
		}
	})

	// Scenario 5: Corrupted primary index file.
	t.Run("5_corrupted_primary_index_file", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		indexPath := filepath.Join(storeDir, repoID, "index.json")

		payloads := []struct {
			name string
			body string
		}{
			{"truncated_json", `{"manifest":{"schema_version":1,"repository_id":`},
			{"garbage", `not-json-at-all`},
			{"empty_bytes", ``},
			{"null", `null`},
			{"empty_object", `{}`},
			{"wrong_schema", `{"manifest":{"schema_version":999,"repository_id":"` + repoID + `"},"documents":[]}`},
			{"wrong_repo_id", `{"manifest":{"schema_version":1,"repository_id":"wrong-id"},"documents":[]}`},
			{"dangling_chunk_ref", `{"manifest":{"schema_version":1,"repository_id":"` + repoID + `","files":{"app.go":{"sha256":"abc","chunk_ids":[99]}}},"documents":[]}`},
		}

		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(indexPath, []byte(tc.body), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				store := &FilesystemIndexStore{BaseDir: storeDir}
				idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}

				if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
					t.Errorf("store.Load() error = %v, want ErrCorruptedIndex", err)
				}
				if _, err := idx.Load(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
					t.Errorf("idx.Load() error = %v, want ErrCorruptedIndex", err)
				}
				if _, err := idx.Index(ctx, rootDir); !errors.Is(err, ErrCorruptedIndex) {
					t.Errorf("idx.Index() error = %v, want ErrCorruptedIndex", err)
				}
			})
		}
	})

	// Scenario 6: Leftover temporary index files.
	t.Run("6_leftover_temporary_index_files", func(t *testing.T) {
		t.Run("alongside_valid_index", func(t *testing.T) {
			rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
			repoDir := filepath.Join(storeDir, repoID)
			for _, name := range []string{"index.json.tmp", "index.json.stale-1.tmp", "index.json.stale-2.tmp"} {
				if err := os.WriteFile(filepath.Join(repoDir, name), []byte("{incomplete"), 0o600); err != nil {
					t.Fatalf("WriteFile(%q) error = %v", name, err)
				}
			}
			assertValidReloadedState(t, storeDir, rootDir, "VersionOne")
		})

		t.Run("without_primary_index", func(t *testing.T) {
			rootDir := t.TempDir()
			storeDir := t.TempDir()
			repoID, _ := CanonicalRepositoryID(rootDir)
			if err := os.WriteFile(filepath.Join(rootDir, "app.go"), []byte(v1Source), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			repoDir := filepath.Join(storeDir, repoID)
			if err := os.MkdirAll(repoDir, 0o700); err != nil {
				t.Fatalf("MkdirAll() error = %v", err)
			}
			if err := os.WriteFile(filepath.Join(repoDir, "index.json.orphan.tmp"), []byte("{incomplete"), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			store := &FilesystemIndexStore{BaseDir: storeDir}
			loaded, err := store.Load(ctx, repoID)
			if err != nil || loaded != nil {
				t.Fatalf("store.Load() = (%+v, %v), want (nil, nil)", loaded, err)
			}

			idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}
			if _, err := idx.Index(ctx, rootDir); err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			assertValidReloadedState(t, storeDir, rootDir, "VersionOne")
		})
	})

	// Scenario 7: Missing index file.
	t.Run("7_missing_index_file", func(t *testing.T) {
		rootDir := t.TempDir()
		storeDir := t.TempDir()
		repoID, _ := CanonicalRepositoryID(rootDir)
		if err := os.WriteFile(filepath.Join(rootDir, "app.go"), []byte(v1Source), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		store := &FilesystemIndexStore{BaseDir: storeDir}
		if loaded, err := store.Load(ctx, repoID); err != nil || loaded != nil {
			t.Fatalf("store.Load() on missing file = (%+v, %v), want (nil, nil)", loaded, err)
		}

		idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}
		if _, err := idx.Load(ctx, rootDir); err == nil || !strings.Contains(err.Error(), "no persisted index") {
			t.Fatalf("idx.Load() on missing file error = %v, want 'no persisted index'", err)
		}

		state, err := idx.Index(ctx, rootDir)
		if err != nil {
			t.Fatalf("initial Index() error = %v", err)
		}
		if state.Stats.FullReindex || state.Stats.FilesAdded != 1 {
			t.Fatalf("unexpected initial stats: %+v", state.Stats)
		}
		assertValidReloadedState(t, storeDir, rootDir, "VersionOne")
	})

	// Scenario 8: Concurrent indexing attempts and concurrent readers.
	t.Run("8_concurrent_indexing_attempts", func(t *testing.T) {
		rootDir, repoID, storeDir, _ := newFaultTestRepo(t, v1Source)
		for i := 1; i <= 3; i++ {
			name := fmt.Sprintf("extra_%d.go", i)
			body := fmt.Sprintf("package main\n\nfunc Extra%d() {}\n", i)
			if err := os.WriteFile(filepath.Join(rootDir, name), []byte(body), 0o600); err != nil {
				t.Fatalf("WriteFile(%q) error = %v", name, err)
			}
		}

		const numIndexers = 4
		const numReaders = 4
		var wg sync.WaitGroup
		errCh := make(chan error, numIndexers+numReaders)

		for i := 0; i < numIndexers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := &FilesystemIndexStore{BaseDir: storeDir}
				idx := &IncrementalIndexer{
					Config:   DefaultIndexConfig(),
					Embedder: &testEmbedderWithTracking{},
					Store:    s,
				}
				state, err := idx.Index(ctx, rootDir)
				if err != nil {
					errCh <- fmt.Errorf("concurrent Index: %w", err)
					return
				}
				if len(state.Documents) != 4 {
					errCh <- fmt.Errorf("concurrent Index got %d docs, want 4", len(state.Documents))
				}
			}()
		}

		for i := 0; i < numReaders; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := &FilesystemIndexStore{BaseDir: storeDir}
				for j := 0; j < 10; j++ {
					loaded, err := s.Load(ctx, repoID)
					if err != nil {
						errCh <- fmt.Errorf("concurrent Load: %w", err)
						return
					}
					if loaded != nil && len(loaded.Documents) != 1 && len(loaded.Documents) != 4 {
						errCh <- fmt.Errorf("observed partial document count %d", len(loaded.Documents))
						return
					}
				}
			}()
		}

		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}

		freshIdx := &IncrementalIndexer{Config: DefaultIndexConfig(), Store: &FilesystemIndexStore{BaseDir: storeDir}}
		final, err := freshIdx.Load(ctx, rootDir)
		if err != nil {
			t.Fatalf("final Load() error = %v", err)
		}
		if len(final.Documents) != 4 || len(final.Manifest.Files) != 4 {
			t.Fatalf("final state incomplete: files=%d docs=%d", len(final.Manifest.Files), len(final.Documents))
		}
		assertManifestMatchesDocuments(t, final)

		matches, _ := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
		if len(matches) != 0 {
			t.Fatalf("leftover temp files after concurrent indexing: %v", matches)
		}
	})
}
