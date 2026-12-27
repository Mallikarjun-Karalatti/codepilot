package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrCorruptedIndex indicates that persisted index data could not be decoded
// or failed structural integrity checks.
var ErrCorruptedIndex = errors.New("corrupted persisted index")

// ErrIndexNotFound indicates that no persisted index exists yet for a repository.
var ErrIndexNotFound = errors.New("no persisted index")

// PersistedIndex is the on-disk index: manifest metadata plus embeddings.
// Relationship and lexical state are rebuilt on load so IDs stay consistent
// with the stored chunks without duplicating graph internals in the manifest.
type PersistedIndex struct {
	Manifest  RepositoryManifest `json:"manifest"`
	Documents []CodeDocument     `json:"documents"`
}

// IndexStore loads and atomically commits a repository index.
type IndexStore interface {
	Load(ctx context.Context, repositoryID string) (*PersistedIndex, error)
	Commit(ctx context.Context, repositoryID string, state *PersistedIndex) error
}

// FilesystemIndexStore keeps one index.json per repository under BaseDir.
type FilesystemIndexStore struct {
	BaseDir string

	ops *storeOps
}

type storeOps struct {
	write   func(f *os.File, data []byte) (int, error)
	sync    func(f *os.File) error
	close   func(f *os.File) error
	rename  func(oldPath, newPath string) error
	syncDir func(dir string) error
}

type keyedRepoMutex struct {
	mu   sync.Mutex
	refs int
}

var (
	repoMutexRegistryMu sync.Mutex
	repoMutexRegistry   = make(map[string]*keyedRepoMutex)
)

func lockRepoMutex(ctx context.Context, key string) (func(), error) {
	repoMutexRegistryMu.Lock()
	entry, ok := repoMutexRegistry[key]
	if !ok {
		entry = &keyedRepoMutex{}
		repoMutexRegistry[key] = entry
	}
	entry.refs++
	repoMutexRegistryMu.Unlock()

	locked := make(chan struct{})
	go func() {
		entry.mu.Lock()
		close(locked)
	}()

	select {
	case <-locked:
		return func() {
			entry.mu.Unlock()
			releaseRepoMutex(key, entry)
		}, nil
	case <-ctx.Done():
		// Ensure the goroutine eventually releases the mutex if it acquires it after cancellation.
		go func() {
			<-locked
			entry.mu.Unlock()
			releaseRepoMutex(key, entry)
		}()
		return nil, ctx.Err()
	}
}

func releaseRepoMutex(key string, entry *keyedRepoMutex) {
	repoMutexRegistryMu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(repoMutexRegistry, key)
	}
	repoMutexRegistryMu.Unlock()
}

func NewFilesystemIndexStore(baseDir string) (*FilesystemIndexStore, error) {
	if baseDir == "" {
		dir, err := DefaultCodePilotCacheDir()
		if err != nil {
			return nil, err
		}
		baseDir = dir
	}
	return &FilesystemIndexStore{BaseDir: baseDir}, nil
}

func validateRepositoryID(repositoryID string) error {
	if repositoryID == "" {
		return fmt.Errorf("repository id must not be empty")
	}
	if repositoryID == "." || repositoryID == ".." {
		return fmt.Errorf("invalid repository id %q", repositoryID)
	}
	if strings.ContainsAny(repositoryID, `/\`) || strings.ContainsRune(repositoryID, '\x00') {
		return fmt.Errorf("invalid repository id %q: must not contain path separators", repositoryID)
	}
	if filepath.Base(repositoryID) != repositoryID || filepath.Clean(repositoryID) != repositoryID {
		return fmt.Errorf("invalid repository id %q", repositoryID)
	}
	return nil
}

func (s *FilesystemIndexStore) repoDir(repositoryID string) string {
	return filepath.Join(s.BaseDir, repositoryID)
}

func (s *FilesystemIndexStore) lockKey(repositoryID string) string {
	dir := s.repoDir(repositoryID)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Clean(dir)
}

// LockRepository acquires an exclusive in-process and cross-process lock for
// the given repositoryID until the returned unlock function is called.
func (s *FilesystemIndexStore) LockRepository(ctx context.Context, repositoryID string) (func(), error) {
	if s == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := validateRepositoryID(repositoryID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dir := s.repoDir(repositoryID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create index dir %q: %w", dir, err)
	}

	unlockMem, err := lockRepoMutex(ctx, s.lockKey(repositoryID))
	if err != nil {
		return nil, err
	}

	lockPath := filepath.Join(dir, "index.lock")
	lockFile, err := lockFileExclusive(ctx, lockPath)
	if err != nil {
		unlockMem()
		return nil, err
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			unlockFile(lockFile)
			unlockMem()
		})
	}, nil
}

// ValidatePersistedIndex verifies structural integrity of a loaded or
// about-to-be-committed PersistedIndex.
func ValidatePersistedIndex(expectedRepoID string, state *PersistedIndex) error {
	if state == nil {
		return fmt.Errorf("%w: persisted index is nil", ErrCorruptedIndex)
	}
	if state.Manifest.SchemaVersion != indexSchemaVersion {
		return fmt.Errorf(
			"%w: unsupported schema version %d (want %d)",
			ErrCorruptedIndex,
			state.Manifest.SchemaVersion,
			indexSchemaVersion,
		)
	}
	if state.Manifest.RepositoryID == "" {
		return fmt.Errorf("%w: manifest repository_id is empty", ErrCorruptedIndex)
	}
	if expectedRepoID != "" && state.Manifest.RepositoryID != expectedRepoID {
		return fmt.Errorf(
			"%w: repository id mismatch: manifest %q, expected %q",
			ErrCorruptedIndex,
			state.Manifest.RepositoryID,
			expectedRepoID,
		)
	}

	docIDs := make(map[int]struct{}, len(state.Documents))
	for _, doc := range state.Documents {
		id := doc.Chunk.ID
		if id <= 0 {
			return fmt.Errorf("%w: invalid chunk id %d", ErrCorruptedIndex, id)
		}
		if _, dup := docIDs[id]; dup {
			return fmt.Errorf("%w: duplicate chunk id %d", ErrCorruptedIndex, id)
		}
		docIDs[id] = struct{}{}
	}

	for path, meta := range state.Manifest.Files {
		for _, id := range meta.ChunkIDs {
			if _, ok := docIDs[id]; !ok {
				return fmt.Errorf(
					"%w: manifest chunk id %d missing for file %q",
					ErrCorruptedIndex,
					id,
					path,
				)
			}
		}
	}

	return nil
}

func (s *FilesystemIndexStore) Load(ctx context.Context, repositoryID string) (*PersistedIndex, error) {
	if s == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := validateRepositoryID(repositoryID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Join(s.repoDir(repositoryID), "index.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read index %q: %w", path, err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: decode index %q: file is empty", ErrCorruptedIndex, path)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%w: decode index %q: unexpected null payload", ErrCorruptedIndex, path)
	}
	var state PersistedIndex
	if err := json.Unmarshal(trimmed, &state); err != nil {
		return nil, fmt.Errorf("%w: decode index %q: %v", ErrCorruptedIndex, path, err)
	}
	if err := ValidatePersistedIndex(repositoryID, &state); err != nil {
		return nil, fmt.Errorf("validate index %q: %w", path, err)
	}
	return &state, nil
}

func (s *FilesystemIndexStore) Commit(ctx context.Context, repositoryID string, state *PersistedIndex) error {
	if s == nil {
		return fmt.Errorf("index store must not be nil")
	}
	if err := validateRepositoryID(repositoryID); err != nil {
		return err
	}
	if state == nil {
		return fmt.Errorf("persisted index must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	unlock, err := s.LockRepository(ctx, repositoryID)
	if err != nil {
		return err
	}
	defer unlock()

	return s.commitUnlocked(ctx, repositoryID, state)
}

func (s *FilesystemIndexStore) commitUnlocked(ctx context.Context, repositoryID string, state *PersistedIndex) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidatePersistedIndex(repositoryID, state); err != nil {
		return fmt.Errorf("validate index before commit: %w", err)
	}

	dir := s.repoDir(repositoryID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create index dir %q: %w", dir, err)
	}

	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode index: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	writeFn := (*os.File).Write
	syncFn := (*os.File).Sync
	closeFn := (*os.File).Close
	renameFn := os.Rename
	syncDirFn := syncDir
	if s.ops != nil {
		if s.ops.write != nil {
			writeFn = s.ops.write
		}
		if s.ops.sync != nil {
			syncFn = s.ops.sync
		}
		if s.ops.close != nil {
			closeFn = s.ops.close
		}
		if s.ops.rename != nil {
			renameFn = s.ops.rename
		}
		if s.ops.syncDir != nil {
			syncDirFn = s.ops.syncDir
		}
	}

	file, err := os.CreateTemp(dir, "index.json.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp index in %q: %w", dir, err)
	}
	tmp := file.Name()
	committed := false
	fileClosed := false
	defer func() {
		if !fileClosed {
			_ = closeFn(file)
		}
		if !committed {
			if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("remove temp index %q: %w", tmp, rmErr))
			}
		}
	}()

	n, err := writeFn(file, data)
	if err != nil {
		return fmt.Errorf("write temp index %q: %w", tmp, err)
	}
	if n != len(data) {
		return fmt.Errorf("short write temp index %q: wrote %d of %d bytes", tmp, n, len(data))
	}
	if err := syncFn(file); err != nil {
		return fmt.Errorf("sync temp index %q: %w", tmp, err)
	}
	fileClosed = true
	if err := closeFn(file); err != nil {
		return fmt.Errorf("close temp index %q: %w", tmp, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	final := filepath.Join(dir, "index.json")
	if err := renameFn(tmp, final); err != nil {
		return fmt.Errorf("commit index %q: %w", final, err)
	}
	committed = true

	if err := syncDirFn(dir); err != nil {
		return fmt.Errorf("sync index dir %q: %w", dir, err)
	}
	return nil
}
