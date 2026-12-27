package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func samplePersistedIndex(repoID, name string) *PersistedIndex {
	return &PersistedIndex{
		Manifest: RepositoryManifest{
			SchemaVersion:          indexSchemaVersion,
			RepositoryID:           repoID,
			IndexConfigFingerprint: "fp-test",
			Files: map[string]ManifestFile{
				"main.go": {
					SHA256:   strings.Repeat("a", 64),
					Size:     10,
					ChunkIDs: []int{1},
				},
			},
		},
		Documents: []CodeDocument{
			{
				Chunk:     CodeChunk{ID: 1, SourceFile: "main.go", Name: name},
				Embedding: []float64{1, 2, 3, 4},
			},
		},
	}
}

func TestPersistenceHardening_SuccessAndOperationOrder(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	repoID := "order_repo"

	var order []string
	store := &FilesystemIndexStore{
		BaseDir: storeDir,
		ops: &storeOps{
			write: func(f *os.File, data []byte) (int, error) {
				order = append(order, "write")
				return f.Write(data)
			},
			sync: func(f *os.File) error {
				order = append(order, "sync")
				return f.Sync()
			},
			close: func(f *os.File) error {
				order = append(order, "close")
				return f.Close()
			},
			rename: func(oldPath, newPath string) error {
				order = append(order, "rename")
				return os.Rename(oldPath, newPath)
			},
			syncDir: func(dir string) error {
				order = append(order, "syncDir")
				return syncDir(dir)
			},
		},
	}

	want := samplePersistedIndex(repoID, "Initial")
	if err := store.Commit(ctx, repoID, want); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	wantOrder := []string{
		"write", "sync", "close", "rename", "syncDir", // vectors.<gen>.bin
		"write", "sync", "close", "rename", "syncDir", // index.json
	}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("operation order = %v, want %v", order, wantOrder)
	}

	got, err := store.Load(ctx, repoID)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got.Manifest.SchemaVersion != indexStorageVersionV2 || got.Manifest.VectorDType != "float64" || got.Manifest.VectorFile == "" {
		t.Fatalf("expected v2 float64 manifest, got %+v", got.Manifest)
	}
	if !reflect.DeepEqual(got.Documents, want.Documents) {
		t.Fatalf("loaded documents mismatch:\ngot:  %+v\nwant: %+v", got.Documents, want.Documents)
	}

	matches, err := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
	if err != nil {
		t.Fatalf("Glob() error = %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files after successful commit: %v", matches)
	}
}

func TestPersistenceHardening_WriteSyncCloseRenameFailuresAndTempIsolation(t *testing.T) {
	ctx := context.Background()
	repoID := "failure_repo"

	cases := []struct {
		name      string
		wantErr   string
		buildOps  func(events *[]string) *storeOps
		wantSteps []string
	}{
		{
			name:    "write error",
			wantErr: "write temp vector file",
			buildOps: func(events *[]string) *storeOps {
				return &storeOps{
					write: func(_ *os.File, _ []byte) (int, error) {
						*events = append(*events, "write")
						return 0, errors.New("disk full")
					},
					sync: func(f *os.File) error {
						*events = append(*events, "sync")
						return f.Sync()
					},
					close: func(f *os.File) error {
						*events = append(*events, "close")
						return f.Close()
					},
					rename: func(oldPath, newPath string) error {
						*events = append(*events, "rename")
						return os.Rename(oldPath, newPath)
					},
				}
			},
			wantSteps: []string{"write", "close"},
		},
		{
			name:    "short write without error",
			wantErr: "short write temp vector file",
			buildOps: func(events *[]string) *storeOps {
				return &storeOps{
					write: func(f *os.File, data []byte) (int, error) {
						*events = append(*events, "write")
						return f.Write(data[:len(data)/2])
					},
					close: func(f *os.File) error {
						*events = append(*events, "close")
						return f.Close()
					},
				}
			},
			wantSteps: []string{"write", "close"},
		},
		{
			name:    "sync error",
			wantErr: "sync temp vector file",
			buildOps: func(events *[]string) *storeOps {
				return &storeOps{
					write: func(f *os.File, data []byte) (int, error) {
						*events = append(*events, "write")
						return f.Write(data)
					},
					sync: func(_ *os.File) error {
						*events = append(*events, "sync")
						return errors.New("simulated fsync failure")
					},
					close: func(f *os.File) error {
						*events = append(*events, "close")
						return f.Close()
					},
					rename: func(oldPath, newPath string) error {
						*events = append(*events, "rename")
						return os.Rename(oldPath, newPath)
					},
				}
			},
			wantSteps: []string{"write", "sync", "close"},
		},
		{
			name:    "close error",
			wantErr: "close temp vector file",
			buildOps: func(events *[]string) *storeOps {
				return &storeOps{
					write: func(f *os.File, data []byte) (int, error) {
						*events = append(*events, "write")
						return f.Write(data)
					},
					sync: func(f *os.File) error {
						*events = append(*events, "sync")
						return f.Sync()
					},
					close: func(f *os.File) error {
						*events = append(*events, "close")
						_ = f.Close()
						return errors.New("simulated close failure")
					},
					rename: func(oldPath, newPath string) error {
						*events = append(*events, "rename")
						return os.Rename(oldPath, newPath)
					},
				}
			},
			wantSteps: []string{"write", "sync", "close"},
		},
		{
			name:    "rename error",
			wantErr: "commit vector file",
			buildOps: func(events *[]string) *storeOps {
				return &storeOps{
					write: func(f *os.File, data []byte) (int, error) {
						*events = append(*events, "write")
						return f.Write(data)
					},
					sync: func(f *os.File) error {
						*events = append(*events, "sync")
						return f.Sync()
					},
					close: func(f *os.File) error {
						*events = append(*events, "close")
						return f.Close()
					},
					rename: func(_, _ string) error {
						*events = append(*events, "rename")
						return errors.New("simulated rename failure")
					},
					syncDir: func(_ string) error {
						*events = append(*events, "syncDir")
						return nil
					},
				}
			},
			wantSteps: []string{"write", "sync", "close", "rename"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := t.TempDir()
			baseStore := &FilesystemIndexStore{BaseDir: storeDir}
			initial := samplePersistedIndex(repoID, "StableV1")
			if err := baseStore.Commit(ctx, repoID, initial); err != nil {
				t.Fatalf("initial Commit() error = %v", err)
			}

			// Simulate another writer's temp file; failed cleanup must NOT delete it.
			otherWriterTmp := filepath.Join(storeDir, repoID, "index.json.otherwriter.tmp")
			if err := os.WriteFile(otherWriterTmp, []byte("other writer data"), 0o600); err != nil {
				t.Fatalf("WriteFile(otherWriterTmp) error = %v", err)
			}

			var events []string
			failingStore := &FilesystemIndexStore{
				BaseDir: storeDir,
				ops:     tc.buildOps(&events),
			}
			err := failingStore.Commit(ctx, repoID, samplePersistedIndex(repoID, "AttemptV2"))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Commit() error = %v, want substring %q", err, tc.wantErr)
			}
			if !reflect.DeepEqual(events, tc.wantSteps) {
				t.Fatalf("steps = %v, want %v", events, tc.wantSteps)
			}

			// Only the pre-existing other writer temp file should remain.
			matches, globErr := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
			if globErr != nil {
				t.Fatalf("Glob() error = %v", globErr)
			}
			if len(matches) != 1 || matches[0] != otherWriterTmp {
				t.Fatalf("temp files after failed commit = %v, want only [%s]", matches, otherWriterTmp)
			}

			// Prior valid index must remain intact.
			loaded, err := baseStore.Load(ctx, repoID)
			if err != nil {
				t.Fatalf("Load() after failure error = %v", err)
			}
			if loaded.Documents[0].Chunk.Name != "StableV1" {
				t.Fatalf("prior index corrupted after failure: %+v", loaded.Documents)
			}
		})
	}
}

func TestPersistenceHardening_IncompleteTempFileAndCorruptedIndexRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("incomplete temp file with no index.json allows clean recovery", func(t *testing.T) {
		storeDir := t.TempDir()
		repoID := "incomplete_only_repo"
		repoDir := filepath.Join(storeDir, repoID)
		if err := os.MkdirAll(repoDir, 0o700); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "index.json.crashed.tmp"), []byte(`{"manifest":`), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		store := &FilesystemIndexStore{BaseDir: storeDir}
		loaded, err := store.Load(ctx, repoID)
		if err != nil || loaded != nil {
			t.Fatalf("Load() = (%+v, %v), want (nil, nil)", loaded, err)
		}

		state := samplePersistedIndex(repoID, "Recovered")
		if err := store.Commit(ctx, repoID, state); err != nil {
			t.Fatalf("Commit() recovery error = %v", err)
		}
		got, err := store.Load(ctx, repoID)
		if err != nil || got.Documents[0].Chunk.Name != "Recovered" {
			t.Fatalf("Load() after recovery = (%+v, %v)", got, err)
		}
	})

	t.Run("corrupted index.json returns ErrCorruptedIndex", func(t *testing.T) {
		storeDir := t.TempDir()
		repoID := "corrupt_repo"
		repoDir := filepath.Join(storeDir, repoID)
		if err := os.MkdirAll(repoDir, 0o700); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "index.json"), []byte(`{"manifest":{"schema_version":1,"repository_id":`), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		store := &FilesystemIndexStore{BaseDir: storeDir}
		if _, err := store.Load(ctx, repoID); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Load() error = %v, want ErrCorruptedIndex", err)
		}
	})
}

func TestPersistenceHardening_ConcurrentWritersAndReadersNeverObservePartialState(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	repoID := "concurrent_hardening_repo"

	const writers = 4
	const iters = 20
	var wg sync.WaitGroup
	errCh := make(chan error, writers*2)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := &FilesystemIndexStore{BaseDir: storeDir}
			for i := 0; i < iters; i++ {
				state := samplePersistedIndex(repoID, fmt.Sprintf("Writer%d_Iter%d", id, i))
				if err := s.Commit(ctx, repoID, state); err != nil {
					errCh <- err
					return
				}
			}
		}(w)

		wg.Add(1)
		go func() {
			defer wg.Done()
			s := &FilesystemIndexStore{BaseDir: storeDir}
			for i := 0; i < iters; i++ {
				loaded, err := s.Load(ctx, repoID)
				if err != nil {
					errCh <- err
					return
				}
				if loaded != nil && (len(loaded.Documents) != 1 || !strings.HasPrefix(loaded.Documents[0].Chunk.Name, "Writer")) {
					errCh <- fmt.Errorf("unexpected partial or invalid state: %+v", loaded)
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

	matches, _ := filepath.Glob(filepath.Join(storeDir, repoID, "index.json*.tmp"))
	if len(matches) != 0 {
		t.Fatalf("leftover temp files after concurrent writes: %v", matches)
	}
}
