package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultStaleTempAge is the minimum age before an orphaned index.json.*.tmp
// file is eligible for stale temp-file cleanup.
const DefaultStaleTempAge = time.Hour

// ErrCorruptedIndex indicates that persisted index data could not be decoded
// or failed structural integrity checks.
var ErrCorruptedIndex = errors.New("corrupted persisted index")

// ErrIndexNotFound indicates that no persisted index exists yet for a repository.
var ErrIndexNotFound = errors.New("no persisted index")

// ErrIndexConfigMismatch indicates that a persisted index was built with a
// different indexing configuration fingerprint than the current configuration.
var ErrIndexConfigMismatch = errors.New("index configuration mismatch")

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

// FilesystemIndexStore keeps index.json (metadata) and immutable generation
// vector sidecars (vectors.<gen>.bin) per repository under BaseDir.
// Reader/GC coordination relies on the advisory index.lock file; external
// readers that bypass LockRepository are outside this guarantee.
type FilesystemIndexStore struct {
	BaseDir string

	ops         *storeOps
	vectorDType uint8 // 0 defaults to vectorDTypeFloat32
}

// SetVectorDType selects the persisted binary vector format ("float32" or
// "float64"; empty string resets to the default "float32"). Decoding always
// supports both formats regardless of the configured write dtype.
func (s *FilesystemIndexStore) SetVectorDType(name string) error {
	if s == nil {
		return fmt.Errorf("index store must not be nil")
	}
	if name == "" {
		s.vectorDType = 0
		return nil
	}
	dtype, _, err := parseVectorDTypeName(name)
	if err != nil {
		return err
	}
	s.vectorDType = dtype
	return nil
}

// effectiveVectorDType defaults to float32 based on Phase 4.3 empirical
// evaluation (1,126 chunks across 3 Go repos, 66 queries, qwen3-embedding:latest,
// 0 ranking diffs vs float64). Callers needing full float64 precision can call
// SetVectorDType("float64").
func (s *FilesystemIndexStore) effectiveVectorDType() uint8 {
	if s != nil && s.vectorDType != 0 {
		return s.vectorDType
	}
	return vectorDTypeFloat32
}

type storeOps struct {
	write   func(f *os.File, data []byte) (int, error)
	sync    func(f *os.File) error
	close   func(f *os.File) error
	rename  func(oldPath, newPath string) error
	syncDir func(dir string) error
	remove  func(path string) error
	now     func() time.Time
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

func isTempIndexFileName(name string) bool {
	if strings.ContainsAny(name, `/\`+"\x00") {
		return false
	}
	if isVectorTempFileName(name) {
		return true
	}
	return strings.HasPrefix(name, "index.json.") &&
		strings.HasSuffix(name, ".tmp") &&
		len(name) > len("index.json..tmp")
}

func cleanupUnreferencedVectorFilesUnlocked(dir, activeVectorFile string, removeFn func(string) error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !isVectorFileName(name) || name == activeVectorFile {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		_ = removeFn(fullPath)
	}
}

func resolveStaleTempAge(minAge time.Duration) (time.Duration, error) {
	if minAge < 0 {
		return 0, fmt.Errorf("stale temp minAge must not be negative: %v", minAge)
	}
	if minAge == 0 {
		return DefaultStaleTempAge, nil
	}
	return minAge, nil
}

func (s *FilesystemIndexStore) nowFn() func() time.Time {
	if s.ops != nil && s.ops.now != nil {
		return s.ops.now
	}
	return time.Now
}

func (s *FilesystemIndexStore) removeFn() func(string) error {
	if s.ops != nil && s.ops.remove != nil {
		return s.ops.remove
	}
	return os.Remove
}

func findStaleTempFiles(dir string, now time.Time, minAge time.Duration) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read index dir %q: %w", dir, err)
	}

	var stale []string
	for _, entry := range entries {
		name := entry.Name()
		if !isTempIndexFileName(name) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, err := os.Lstat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("lstat temp index %q: %w", fullPath, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) >= minAge {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	return stale, nil
}

func cleanupStaleTempFilesUnlocked(dir string, now time.Time, minAge time.Duration, removeFn func(string) error) ([]string, error) {
	stale, err := findStaleTempFiles(dir, now, minAge)
	if err != nil {
		return nil, err
	}
	var removed []string
	var removeErrs error
	for _, name := range stale {
		fullPath := filepath.Join(dir, name)
		if rmErr := removeFn(fullPath); rmErr != nil {
			if errors.Is(rmErr, os.ErrNotExist) {
				continue
			}
			removeErrs = errors.Join(removeErrs, fmt.Errorf("remove stale temp index %q: %w", fullPath, rmErr))
			continue
		}
		removed = append(removed, name)
	}
	return removed, removeErrs
}

// DetectStaleTempFiles performs a read-only scan for orphaned index.json.*.tmp
// regular files older than minAge (defaults to DefaultStaleTempAge when 0).
func (s *FilesystemIndexStore) DetectStaleTempFiles(ctx context.Context, repositoryID string, minAge time.Duration) ([]string, error) {
	if s == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := validateRepositoryID(repositoryID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	effectiveAge, err := resolveStaleTempAge(minAge)
	if err != nil {
		return nil, err
	}
	return findStaleTempFiles(s.repoDir(repositoryID), s.nowFn()(), effectiveAge)
}

// CleanupStaleTempFiles acquires the repository lock and removes orphaned
// index.json.*.tmp regular files older than minAge (defaults to DefaultStaleTempAge when 0).
// Symlinks, directories, index.json, index.lock, and unrelated files are never touched.
func (s *FilesystemIndexStore) CleanupStaleTempFiles(ctx context.Context, repositoryID string, minAge time.Duration) ([]string, error) {
	if s == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := validateRepositoryID(repositoryID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	effectiveAge, err := resolveStaleTempAge(minAge)
	if err != nil {
		return nil, err
	}
	unlock, err := s.LockRepository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return cleanupStaleTempFilesUnlocked(s.repoDir(repositoryID), s.nowFn()(), effectiveAge, s.removeFn())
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
	if state.Manifest.SchemaVersion != indexStorageVersionV1 && state.Manifest.SchemaVersion != indexStorageVersionV2 {
		return fmt.Errorf(
			"%w: unsupported schema version %d (want %d or %d)",
			ErrCorruptedIndex,
			state.Manifest.SchemaVersion,
			indexStorageVersionV1,
			indexStorageVersionV2,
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
	dir := s.repoDir(repositoryID)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat index dir %q: %w", dir, err)
	}

	unlock, err := s.LockRepository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	return s.loadUnlocked(ctx, repositoryID)
}

func (s *FilesystemIndexStore) loadUnlocked(ctx context.Context, repositoryID string) (*PersistedIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := s.repoDir(repositoryID)
	path := filepath.Join(dir, "index.json")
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
	if state.Manifest.SchemaVersion == indexStorageVersionV2 {
		if len(state.Documents) == 0 {
			if state.Manifest.VectorFile != "" ||
				state.Manifest.VectorSHA256 != "" ||
				state.Manifest.VectorDType != "" ||
				state.Manifest.VectorDim != 0 ||
				state.Manifest.VectorCount != 0 {
				return nil, fmt.Errorf("%w: unexpected vector metadata for empty document set", ErrCorruptedIndex)
			}
			return &state, nil
		}
		if state.Manifest.VectorCount != len(state.Documents) {
			return nil, fmt.Errorf(
				"%w: vector_count %d does not match document count %d",
				ErrCorruptedIndex,
				state.Manifest.VectorCount,
				len(state.Documents),
			)
		}
		rootFS, err := os.OpenRoot(dir)
		if err != nil {
			return nil, fmt.Errorf("open index dir %q: %w", dir, err)
		}
		defer rootFS.Close()

		rows, err := decodeVectorFile(
			rootFS,
			state.Manifest.VectorFile,
			state.Manifest.VectorSHA256,
			state.Manifest.VectorDType,
			state.Manifest.VectorDim,
			state.Manifest.VectorCount,
		)
		if err != nil {
			return nil, fmt.Errorf("load vectors for %q: %w", path, err)
		}
		for i := range state.Documents {
			state.Documents[i].Embedding = rows[i]
		}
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

	_, err = s.commitUnlocked(ctx, repositoryID, state)
	return err
}

func (s *FilesystemIndexStore) commitUnlocked(ctx context.Context, repositoryID string, state *PersistedIndex) (committedManifest RepositoryManifest, retErr error) {
	if err := ctx.Err(); err != nil {
		return RepositoryManifest{}, err
	}
	if err := ValidatePersistedIndex(repositoryID, state); err != nil {
		return RepositoryManifest{}, fmt.Errorf("validate index before commit: %w", err)
	}

	dir := s.repoDir(repositoryID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return RepositoryManifest{}, fmt.Errorf("create index dir %q: %w", dir, err)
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

	// Build a non-mutating v2 view of state for persistence.
	v2Manifest := state.Manifest
	v2Manifest.SchemaVersion = indexStorageVersionV2
	v2Manifest.VectorFile = ""
	v2Manifest.VectorSHA256 = ""
	v2Manifest.VectorDType = ""
	v2Manifest.VectorDim = 0
	v2Manifest.VectorCount = 0

	v2Docs := make([]CodeDocument, len(state.Documents))
	for i, doc := range state.Documents {
		v2Docs[i] = CodeDocument{Chunk: doc.Chunk}
	}

	var vecFinal string
	vecCreated := false
	committed := false
	// Deferred rollback and temp-file cleanup call os.Remove directly,
	// matching the index.json temp cleanup path, and bypass ops.remove hooks.
	defer func() {
		if vecCreated && !committed {
			if rmErr := os.Remove(vecFinal); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("remove uncommitted vector file %q: %w", vecFinal, rmErr))
			}
		}
	}()

	if len(state.Documents) > 0 {
		dtype := s.effectiveVectorDType()
		dtypeName, _, err := vectorDTypeName(dtype)
		if err != nil {
			return RepositoryManifest{}, err
		}
		vecBytes, vecSHA, dim, err := encodeVectorFile(state.Documents, dtype)
		if err != nil {
			return RepositoryManifest{}, fmt.Errorf("encode vector file: %w", err)
		}
		vecName, err := generateVectorFileName()
		if err != nil {
			return RepositoryManifest{}, err
		}
		if err := ctx.Err(); err != nil {
			return RepositoryManifest{}, err
		}

		vecTmpFile, err := os.CreateTemp(dir, "vectors.*.tmp")
		if err != nil {
			return RepositoryManifest{}, fmt.Errorf("create temp vector file in %q: %w", dir, err)
		}
		vecTmp := vecTmpFile.Name()
		vecClosed := false
		vecRenamed := false
		cleanupVecTmp := func() {
			if !vecClosed {
				_ = closeFn(vecTmpFile)
			}
			if !vecRenamed {
				_ = os.Remove(vecTmp)
			}
		}
		n, err := writeFn(vecTmpFile, vecBytes)
		if err != nil {
			cleanupVecTmp()
			return RepositoryManifest{}, fmt.Errorf("write temp vector file %q: %w", vecTmp, err)
		}
		if n != len(vecBytes) {
			cleanupVecTmp()
			return RepositoryManifest{}, fmt.Errorf("short write temp vector file %q: wrote %d of %d bytes", vecTmp, n, len(vecBytes))
		}
		if err := syncFn(vecTmpFile); err != nil {
			cleanupVecTmp()
			return RepositoryManifest{}, fmt.Errorf("sync temp vector file %q: %w", vecTmp, err)
		}
		vecClosed = true
		if err := closeFn(vecTmpFile); err != nil {
			cleanupVecTmp()
			return RepositoryManifest{}, fmt.Errorf("close temp vector file %q: %w", vecTmp, err)
		}
		if err := ctx.Err(); err != nil {
			cleanupVecTmp()
			return RepositoryManifest{}, err
		}

		vecFinal = filepath.Join(dir, vecName)
		if err := renameFn(vecTmp, vecFinal); err != nil {
			cleanupVecTmp()
			return RepositoryManifest{}, fmt.Errorf("commit vector file %q: %w", vecFinal, err)
		}
		vecRenamed = true
		vecCreated = true
		if err := syncDirFn(dir); err != nil {
			return RepositoryManifest{}, fmt.Errorf("sync index dir %q after vector write: %w", dir, err)
		}

		v2Manifest.VectorFile = vecName
		v2Manifest.VectorSHA256 = vecSHA
		v2Manifest.VectorDType = dtypeName
		v2Manifest.VectorDim = dim
		v2Manifest.VectorCount = len(state.Documents)
	}

	data, err := json.Marshal(&PersistedIndex{Manifest: v2Manifest, Documents: v2Docs})
	if err != nil {
		return RepositoryManifest{}, fmt.Errorf("encode index: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return RepositoryManifest{}, err
	}

	file, err := os.CreateTemp(dir, "index.json.*.tmp")
	if err != nil {
		return RepositoryManifest{}, fmt.Errorf("create temp index in %q: %w", dir, err)
	}
	tmp := file.Name()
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
		return RepositoryManifest{}, fmt.Errorf("write temp index %q: %w", tmp, err)
	}
	if n != len(data) {
		return RepositoryManifest{}, fmt.Errorf("short write temp index %q: wrote %d of %d bytes", tmp, n, len(data))
	}
	if err := syncFn(file); err != nil {
		return RepositoryManifest{}, fmt.Errorf("sync temp index %q: %w", tmp, err)
	}
	fileClosed = true
	if err := closeFn(file); err != nil {
		return RepositoryManifest{}, fmt.Errorf("close temp index %q: %w", tmp, err)
	}
	if err := ctx.Err(); err != nil {
		return RepositoryManifest{}, err
	}

	final := filepath.Join(dir, "index.json")
	if err := renameFn(tmp, final); err != nil {
		return RepositoryManifest{}, fmt.Errorf("commit index %q: %w", final, err)
	}
	committed = true

	if err := syncDirFn(dir); err != nil {
		return RepositoryManifest{}, fmt.Errorf("sync index dir %q: %w", dir, err)
	}
	// Best-effort cleanup of stale orphaned temp files and unreferenced vector
	// generations after the new index.json is durably committed; caller already
	// holds LockRepository so no Load() can be reading an older generation.
	removeFn := s.removeFn()
	_, _ = cleanupStaleTempFilesUnlocked(dir, s.nowFn()(), DefaultStaleTempAge, removeFn)
	cleanupUnreferencedVectorFilesUnlocked(dir, v2Manifest.VectorFile, removeFn)
	return v2Manifest, nil
}
