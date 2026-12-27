package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"codepilot/internal/telemetry"
)

// IndexStats records work performed (and avoided) during an index update.
type IndexStats struct {
	FilesScanned   int
	FilesAdded     int
	FilesModified  int
	FilesDeleted   int
	FilesUnchanged int
	FilesParsed    int
	ChunksEmbedded int
	ChunksKept     int
	FullReindex    bool
}

// IndexState is the query-ready result of indexing plus its manifest and documents.
type IndexState struct {
	Root      string                 `json:"root"`
	Manifest  RepositoryManifest     `json:"manifest"`
	Documents []CodeDocument         `json:"documents"`
	Chunks    []CodeChunk            `json:"chunks"`
	Stats     IndexStats             `json:"stats"`
	Metrics   telemetry.IndexMetrics `json:"metrics"`
}

// IncrementalIndexer updates a persisted index using ChangeSet classification.
type IncrementalIndexer struct {
	Config   IndexConfig
	Chunker  *CodeChunker
	Embedder Embedder
	Scanner  *RepositoryScanner
	Hasher   FileHasher
	Store    IndexStore
	Logger   telemetry.StructuredLogger

	hooks *indexTestHooks
}

type indexTestHooks struct {
	afterScan    func()
	afterDetect  func()
	onFileRead   func(fullPath string)
	beforeRestat func(fullPath string)
}

type cachedFileRead struct {
	data    []byte
	size    int64
	modTime time.Time
	digest  string
}

type snapshotCacheHasher struct {
	rootDir   string
	rootFS    *os.Root
	hashBytes func([]byte) string
	hooks     *indexTestHooks
	entries   map[string]cachedFileRead
}

func (h *snapshotCacheHasher) HashFile(ctx context.Context, fullPath string) (string, error) {
	relPath, err := filepath.Rel(h.rootDir, fullPath)
	if err != nil {
		return "", fmt.Errorf("rel path for %q: %w", fullPath, err)
	}
	data, size, modTime, err := readFileSnapshotInRoot(ctx, h.rootFS, relPath, fullPath, h.hooks)
	if err != nil {
		return "", err
	}
	digest := h.hashBytes(data)
	h.entries[fullPath] = cachedFileRead{
		data:    data,
		size:    size,
		modTime: modTime,
		digest:  digest,
	}
	return digest, nil
}

// readFileSnapshot opens fullPath once through os.OpenRoot, reads all bytes,
// and compares file metadata before and after reading.
//
// Guarantees:
//   - Confines opening and statting to the repository root (when called via
//     readFileSnapshotInRoot) without EvalSymlinks-then-Open TOCTOU races.
//   - Rejects non-regular files (directories, FIFOs, devices, sockets) both
//     before open(2) via rootFS.Stat and on the opened fd via file.Stat.
//   - Returns data, size, and modTime captured from a single open file descriptor.
//   - Detects concurrent modifications that alter file size, modification time,
//     or cause len(data) to diverge from the post-read stat size.
//
// Limitations:
//   - Without advisory/mandatory file locking, an in-place overwrite of identical
//     byte length occurring within the same filesystem timestamp tick can produce
//     matching before/after (Size, ModTime) metadata and go undetected.
func readFileSnapshot(ctx context.Context, fullPath string, hooks *indexTestHooks) ([]byte, int64, time.Time, error) {
	dir := filepath.Dir(fullPath)
	base := filepath.Base(fullPath)
	rootFS, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	defer rootFS.Close()
	return readFileSnapshotInRoot(ctx, rootFS, base, fullPath, hooks)
}

func readFileSnapshotInRoot(ctx context.Context, rootFS *os.Root, relPath, fullPath string, hooks *indexTestHooks) ([]byte, int64, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, time.Time{}, err
	}
	if hooks != nil && hooks.onFileRead != nil {
		hooks.onFileRead(fullPath)
	}
	if rootFS == nil {
		return nil, 0, time.Time{}, fmt.Errorf("repository root handle must not be nil")
	}
	// Stat through os.OpenRoot before Open so escaping symlinks fail and
	// FIFOs/devices/sockets/directories are rejected without blocking in open(2).
	preInfo, err := rootFS.Stat(relPath)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if preInfo.IsDir() {
		return nil, 0, time.Time{}, fmt.Errorf("path %q is a directory", fullPath)
	}
	if !preInfo.Mode().IsRegular() {
		return nil, 0, time.Time{}, fmt.Errorf("path %q is not a regular file", fullPath)
	}

	file, err := rootFS.Open(relPath)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	defer file.Close()

	before, err := file.Stat()
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if before.IsDir() {
		return nil, 0, time.Time{}, fmt.Errorf("path %q is a directory", fullPath)
	}
	if !before.Mode().IsRegular() {
		return nil, 0, time.Time{}, fmt.Errorf("path %q is not a regular file", fullPath)
	}
	data, err := io.ReadAll(contextReader{ctx: ctx, r: file})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, time.Time{}, err
		}
		return nil, 0, time.Time{}, err
	}
	if hooks != nil && hooks.beforeRestat != nil {
		hooks.beforeRestat(fullPath)
	}
	after, err := file.Stat()
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || int64(len(data)) != after.Size() {
		return nil, 0, time.Time{}, fmt.Errorf("file changed while reading %q", fullPath)
	}
	return data, after.Size(), after.ModTime(), nil
}

type parsedSourceFile struct {
	name        string
	dir         string
	source      string
	size        int64
	modTime     time.Time
	digest      string
	fset        *token.FileSet
	file        *ast.File
	structNames []string
	vanished    bool
}

func (idx *IncrementalIndexer) Index(ctx context.Context, root string) (*IndexState, error) {
	totalStart := time.Now()
	metrics := telemetry.IndexMetrics{StartTime: totalStart}

	if idx == nil {
		return nil, fmt.Errorf("incremental indexer must not be nil")
	}
	if idx.Embedder == nil {
		return nil, fmt.Errorf("embedder must not be nil")
	}
	if idx.Store == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanRoot := filepath.Clean(root)
	repoID, err := CanonicalRepositoryID(cleanRoot)
	if err != nil {
		return nil, err
	}
	fingerprint, err := idx.Config.Fingerprint()
	if err != nil {
		return nil, err
	}

	_, isDefaultHasher := idx.Hasher.(*SHA256FileHasher)
	hasher := idx.Hasher
	if hasher == nil {
		hasher = &SHA256FileHasher{}
	}
	bytesHasher, hasBytesHasher := hasher.(BytesHasher)
	canHashBytes := idx.Hasher == nil || isDefaultHasher || hasBytesHasher
	var hashBytesFn func([]byte) string
	if hasBytesHasher {
		hashBytesFn = bytesHasher.HashBytes
	} else if canHashBytes {
		hashBytesFn = func(data []byte) string {
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:])
		}
	}
	scanner := idx.Scanner
	if scanner == nil {
		scanner = &RepositoryScanner{Options: idx.Config.scannerOptions()}
	}
	chunker := idx.Chunker
	if chunker == nil {
		chunker = &CodeChunker{}
	}

	fsStore, isFSStore := idx.Store.(*FilesystemIndexStore)
	if isFSStore {
		unlock, err := fsStore.LockRepository(ctx, repoID)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}

	var prev *PersistedIndex
	if isFSStore {
		prev, err = fsStore.loadUnlocked(ctx, repoID)
	} else {
		prev, err = idx.Store.Load(ctx, repoID)
	}
	if err != nil {
		return nil, fmt.Errorf("load persisted index: %w", err)
	}
	if prev != nil {
		if err := ValidatePersistedIndex(repoID, prev); err != nil {
			return nil, fmt.Errorf("load persisted index: %w", err)
		}
	}

	scanStart := time.Now()
	snapshots, err := scanner.Scan(ctx, cleanRoot)
	if err != nil {
		return nil, err
	}
	metrics.ScanDuration = time.Since(scanStart)
	if idx.hooks != nil && idx.hooks.afterScan != nil {
		idx.hooks.afterScan()
	}

	rootFS, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, fmt.Errorf("open repository root %q: %w", cleanRoot, err)
	}
	defer rootFS.Close()

	var prevManifest *RepositoryManifest
	if prev != nil {
		prevManifest = &prev.Manifest
	}
	var detectHasher FileHasher = hasher
	var preRead *snapshotCacheHasher
	if canHashBytes {
		preRead = &snapshotCacheHasher{
			rootDir:   cleanRoot,
			rootFS:    rootFS,
			hashBytes: hashBytesFn,
			hooks:     idx.hooks,
			entries:   make(map[string]cachedFileRead),
		}
		detectHasher = preRead
	}
	changeSet, err := (&ChangeDetector{Hasher: detectHasher, RootDir: cleanRoot}).Detect(
		ctx,
		prevManifest,
		repoID,
		fingerprint,
		snapshots,
	)
	if err != nil {
		return nil, err
	}
	if idx.hooks != nil && idx.hooks.afterDetect != nil {
		idx.hooks.afterDetect()
	}

	stats := IndexStats{
		FilesScanned:   len(snapshots),
		FilesAdded:     len(changeSet.Added),
		FilesModified:  len(changeSet.Modified),
		FilesDeleted:   len(changeSet.Deleted),
		FilesUnchanged: len(changeSet.Unchanged),
		FullReindex:    changeSet.FullReindex,
	}

	unchanged := stringSet(changeSet.Unchanged)
	addedSet := stringSet(changeSet.Added)
	modifiedSet := stringSet(changeSet.Modified)
	reprocess := stringSet(append(append([]string{}, changeSet.Added...), changeSet.Modified...))

	keptByFile := make(map[string][]CodeDocument)
	trackedFiles := make(map[string]struct{})
	if prev != nil {
		docsByID := make(map[int]CodeDocument, len(prev.Documents))
		for _, doc := range prev.Documents {
			docsByID[doc.Chunk.ID] = doc
		}
		for path, meta := range prev.Manifest.Files {
			if !unchanged[path] {
				continue
			}
			trackedFiles[path] = struct{}{}
			for _, id := range meta.ChunkIDs {
				doc, ok := docsByID[id]
				if !ok {
					return nil, fmt.Errorf("manifest chunk id %d missing for unchanged file %q", id, path)
				}
				keptByFile[path] = append(keptByFile[path], doc)
				stats.ChunksKept++
			}
		}
	}

	structNamesByDir := structNamesFromDocuments(keptByFile)
	snapshotByPath := make(map[string]FileSnapshot, len(snapshots))

	var toProcess []FileSnapshot
	for _, snap := range snapshots {
		snapshotByPath[snap.Path] = snap
		if reprocess[snap.Path] {
			toProcess = append(toProcess, snap)
		}
	}
	sort.Slice(toProcess, func(i, j int) bool {
		return toProcess[i].Path < toProcess[j].Path
	})

	// 1. Concurrent AST Parsing with bounded worker pool and atomic index dispatch
	// Release raw bytes for any unchanged file that Detect read before spawning workers.
	unchangedMeta := make(map[string]cachedFileRead)
	if preRead != nil {
		for _, path := range changeSet.Unchanged {
			fullPath := filepath.Join(cleanRoot, filepath.FromSlash(path))
			if entry, ok := preRead.entries[fullPath]; ok {
				entry.data = nil
				unchangedMeta[path] = entry
				delete(preRead.entries, fullPath)
			}
		}
	}

	parseStart := time.Now()
	parsedFiles := make([]parsedSourceFile, len(toProcess))
	if len(toProcess) > 0 {
		parseWorkers := idx.Config.EffectiveParseWorkers()
		if parseWorkers > len(toProcess) {
			parseWorkers = len(toProcess)
		}

		parseCtx, cancelParse := context.WithCancel(ctx)
		defer cancelParse()

		var nextParseIdx int64
		var parseErr error
		var parseOnce sync.Once
		var parseWg sync.WaitGroup

		for w := 0; w < parseWorkers; w++ {
			parseWg.Add(1)
			go func() {
				defer parseWg.Done()
				for {
					i := int(atomic.AddInt64(&nextParseIdx, 1) - 1)
					if i >= len(toProcess) || parseCtx.Err() != nil {
						return
					}
					snap := toProcess[i]
					fullPath := filepath.Join(cleanRoot, filepath.FromSlash(snap.Path))
					var (
						sourceBytes []byte
						fileSize    int64
						fileModTime time.Time
						digest      string
						fromCache   bool
						err         error
					)
					if preRead != nil {
						if cached, ok := preRead.entries[fullPath]; ok {
							sourceBytes = cached.data
							fileSize = cached.size
							fileModTime = cached.modTime
							digest = cached.digest
							fromCache = true
						}
					}
					if !fromCache {
						sourceBytes, fileSize, fileModTime, err = readFileSnapshotInRoot(parseCtx, rootFS, filepath.FromSlash(snap.Path), fullPath, idx.hooks)
						if err != nil {
							if errors.Is(err, os.ErrNotExist) {
								parsedFiles[i] = parsedSourceFile{name: snap.Path, vanished: true}
								continue
							}
							if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
								return
							}
							parseOnce.Do(func() {
								parseErr = fmt.Errorf("read %q: %w", snap.Path, err)
								cancelParse()
							})
							return
						}
						if canHashBytes {
							digest = hashBytesFn(sourceBytes)
						}
					}
					source := string(sourceBytes)
					fset := token.NewFileSet()
					file, err := parser.ParseFile(fset, snap.Path, source, 0)
					if err != nil {
						parseOnce.Do(func() {
							parseErr = fmt.Errorf("parse %q: %w", snap.Path, err)
							cancelParse()
						})
						return
					}
					dir := filepath.ToSlash(filepath.Dir(snap.Path))
					var structs []string
					for _, decl := range file.Decls {
						genDecl, ok := decl.(*ast.GenDecl)
						if !ok || genDecl.Tok != token.TYPE {
							continue
						}
						for _, spec := range genDecl.Specs {
							typeSpec, ok := spec.(*ast.TypeSpec)
							if !ok {
								continue
							}
							if _, ok := typeSpec.Type.(*ast.StructType); ok {
								structs = append(structs, typeSpec.Name.Name)
							}
						}
					}
					parsedFiles[i] = parsedSourceFile{
						name:        snap.Path,
						dir:         dir,
						source:      source,
						size:        fileSize,
						modTime:     fileModTime,
						digest:      digest,
						fset:        fset,
						file:        file,
						structNames: structs,
					}
				}
			}()
		}
		parseWg.Wait()
		preRead = nil
		if parseErr != nil {
			return nil, parseErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	preRead = nil
	metrics.ParseDuration = time.Since(parseStart)

	// Combine extracted struct names deterministically and track parsed files (including 0-chunk files)
	parsedMetaByPath := make(map[string]ManifestFile, len(parsedFiles))
	for _, p := range parsedFiles {
		if p.name == "" {
			continue
		}
		if p.vanished {
			if addedSet[p.name] {
				stats.FilesAdded--
			} else if modifiedSet[p.name] {
				stats.FilesModified--
				stats.FilesDeleted++
			}
			continue
		}
		trackedFiles[p.name] = struct{}{}
		parsedMetaByPath[p.name] = ManifestFile{
			Size:    p.size,
			ModTime: p.modTime,
			SHA256:  p.digest,
		}
		if structNamesByDir[p.dir] == nil {
			structNamesByDir[p.dir] = make(map[string]struct{})
		}
		for _, name := range p.structNames {
			structNamesByDir[p.dir][name] = struct{}{}
		}
		stats.FilesParsed++
	}

	// 2. Chunking (reusing parsed ASTs)
	chunkStart := time.Now()
	type fileChunksPair struct {
		path   string
		chunks []CodeChunk
	}
	var fileChunksList []fileChunksPair
	for _, p := range parsedFiles {
		if p.name == "" || p.vanished {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunks, err := chunker.chunkParsedFile(p.name, p.source, p.fset, p.file, structNamesByDir[p.dir])
		if err != nil {
			return nil, fmt.Errorf("chunk %q: %w", p.name, err)
		}
		fileChunksList = append(fileChunksList, fileChunksPair{path: p.name, chunks: chunks})
	}
	metrics.ChunkDuration = time.Since(chunkStart)

	// 3. Concurrent Chunk Embedding with bounded worker pool
	embedStart := time.Now()
	type embedTask struct {
		path     string
		chunk    CodeChunk
		outIndex int
	}
	var tasks []embedTask
	for _, pair := range fileChunksList {
		for _, chunk := range pair.chunks {
			tasks = append(tasks, embedTask{
				path:     pair.path,
				chunk:    chunk,
				outIndex: len(tasks),
			})
		}
	}

	embeddedDocs := make([]CodeDocument, len(tasks))
	if len(tasks) > 0 {
		embedWorkers := idx.Config.EffectiveEmbedWorkers()
		if embedWorkers > len(tasks) {
			embedWorkers = len(tasks)
		}

		embedCtx, cancelEmbed := context.WithCancel(ctx)
		defer cancelEmbed()

		var nextEmbedIdx int64
		var embedErr error
		var embedOnce sync.Once
		var embedWg sync.WaitGroup

		ctxEmbedder, hasCtxEmbed := idx.Embedder.(ContextEmbedder)
		for w := 0; w < embedWorkers; w++ {
			embedWg.Add(1)
			go func() {
				defer embedWg.Done()
				for {
					i := int(atomic.AddInt64(&nextEmbedIdx, 1) - 1)
					if i >= len(tasks) || embedCtx.Err() != nil {
						return
					}
					task := tasks[i]
					var embedding []float64
					var err error
					if hasCtxEmbed {
						embedding, err = ctxEmbedder.EmbedContext(embedCtx, task.chunk.Text)
					} else {
						embedding, err = idx.Embedder.Embed(task.chunk.Text)
					}
					if err != nil {
						embedOnce.Do(func() {
							embedErr = fmt.Errorf("embed chunk %s in %q: %w", task.chunk.Name, task.path, err)
							cancelEmbed()
						})
						return
					}
					if idx.Config.EmbeddingDimension > 0 && len(embedding) != idx.Config.EmbeddingDimension {
						embedOnce.Do(func() {
							embedErr = fmt.Errorf(
								"embedding dimension %d does not match configured %d",
								len(embedding),
								idx.Config.EmbeddingDimension,
							)
							cancelEmbed()
						})
						return
					}
					embeddedDocs[task.outIndex] = CodeDocument{Chunk: task.chunk, Embedding: embedding}
				}
			}()
		}
		embedWg.Wait()
		if embedErr != nil {
			return nil, embedErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats.ChunksEmbedded = len(tasks)
	}
	metrics.EmbedDuration = time.Since(embedStart)

	newByFile := make(map[string][]CodeDocument, len(fileChunksList))
	for _, doc := range embeddedDocs {
		newByFile[doc.Chunk.SourceFile] = append(newByFile[doc.Chunk.SourceFile], doc)
	}

	byFile := make(map[string][]CodeDocument, len(keptByFile)+len(newByFile))
	for path, docs := range keptByFile {
		byFile[path] = docs
	}
	for path, docs := range newByFile {
		byFile[path] = docs
	}

	// Build manifest file metadata before merging documents so any file that
	// vanished before hashing (when using a custom FileHasher) is also removed
	// from byFile and leaves no orphaned chunks.
	files := make(map[string]ManifestFile, len(trackedFiles))
	for path := range trackedFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		snap, ok := snapshotByPath[path]
		if !ok {
			delete(byFile, path)
			continue
		}
		meta := ManifestFile{
			Size:    snap.Size,
			ModTime: snap.ModTime,
		}
		if unchanged[path] && prev != nil {
			if readMeta, ok := unchangedMeta[path]; ok {
				meta.Size = readMeta.size
				meta.ModTime = readMeta.modTime
				meta.SHA256 = readMeta.digest
			} else if prevMeta, exists := prev.Manifest.Files[path]; exists {
				meta.SHA256 = prevMeta.SHA256
			}
		} else if canHashBytes {
			parsedMeta := parsedMetaByPath[path]
			meta.Size = parsedMeta.Size
			meta.ModTime = parsedMeta.ModTime
			meta.SHA256 = parsedMeta.SHA256
		} else if parsedMeta, ok := parsedMetaByPath[path]; ok {
			meta.Size = parsedMeta.Size
			meta.ModTime = parsedMeta.ModTime
		}
		dropVanishedFile := func(path string) {
			delete(byFile, path)
			delete(trackedFiles, path)
			if _, parsed := parsedMetaByPath[path]; parsed {
				stats.FilesParsed--
			}
			stats.ChunksEmbedded -= len(newByFile[path])
			if addedSet[path] {
				stats.FilesAdded--
			} else if modifiedSet[path] {
				stats.FilesModified--
				stats.FilesDeleted++
			}
		}
		if meta.SHA256 == "" {
			fullPath := filepath.Join(cleanRoot, filepath.FromSlash(path))
			digest, err := hasher.HashFile(ctx, fullPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					dropVanishedFile(path)
					continue
				}
				return nil, fmt.Errorf("hash %q for manifest: %w", path, err)
			}
			// Best-effort check for legacy FileHasher (without BytesHasher):
			// compares post-hash (Size, ModTime) against the parsed snapshot.
			// It cannot detect same-size/same-timestamp overwrites, ABA mutations
			// between HashFile and os.Stat, or torn reads inside HashFile.
			if parsedMeta, ok := parsedMetaByPath[path]; ok {
				afterInfo, statErr := os.Stat(fullPath)
				if statErr != nil {
					if errors.Is(statErr, os.ErrNotExist) {
						dropVanishedFile(path)
						continue
					}
					return nil, fmt.Errorf("stat %q after manifest hash: %w", path, statErr)
				}
				if afterInfo.Size() != parsedMeta.Size || !afterInfo.ModTime().Equal(parsedMeta.ModTime) {
					return nil, fmt.Errorf("file %q changed before manifest hashing", path)
				}
			}
			meta.SHA256 = digest
		}
		meta.ModTime = meta.ModTime.UTC().Round(0)
		files[path] = meta
	}

	documents, err := mergeDocumentsByFile(byFile)
	if err != nil {
		return nil, err
	}

	chunkIDsByFile := make(map[string][]int)
	for _, doc := range documents {
		chunkIDsByFile[doc.Chunk.SourceFile] = append(chunkIDsByFile[doc.Chunk.SourceFile], doc.Chunk.ID)
	}
	for path, meta := range files {
		meta.ChunkIDs = chunkIDsByFile[path]
		files[path] = meta
	}

	manifest := RepositoryManifest{
		SchemaVersion:          indexSchemaVersion,
		RepositoryID:           repoID,
		IndexConfigFingerprint: fingerprint,
		GeneratedAt:            time.Now().UTC().Round(0),
		ExcludedDirectories:    idx.Config.normalizedExcluded(),
		IncludeTests:           idx.Config.IncludeTests,
		Files:                  files,
	}

	persistStart := time.Now()
	if isUnchangedManifest(prev, changeSet, stats, fingerprint, files) && (!isFSStore || prev.Manifest.SchemaVersion == indexStorageVersionV2) {
		manifest = prev.Manifest
	} else {
		state := &PersistedIndex{Manifest: manifest, Documents: documents}
		if isFSStore {
			var committedManifest RepositoryManifest
			committedManifest, err = fsStore.commitUnlocked(ctx, repoID, state)
			if err == nil {
				manifest = committedManifest
			}
		} else {
			err = idx.Store.Commit(ctx, repoID, state)
		}
		if err != nil {
			return nil, fmt.Errorf("commit index: %w", err)
		}
		metrics.PersistDuration = time.Since(persistStart)
	}
	metrics.TotalDuration = time.Since(totalStart)

	metrics.FilesScanned = stats.FilesScanned
	metrics.FilesAdded = stats.FilesAdded
	metrics.FilesModified = stats.FilesModified
	metrics.FilesDeleted = stats.FilesDeleted
	metrics.FilesUnchanged = stats.FilesUnchanged
	metrics.FilesParsed = stats.FilesParsed
	metrics.ChunksEmbedded = stats.ChunksEmbedded
	metrics.ChunksKept = stats.ChunksKept
	metrics.ChunksTotal = len(documents)
	metrics.FullReindex = stats.FullReindex

	if idx.Logger != nil {
		idx.Logger.Log("index_completed", map[string]any{
			"repository_id":   repoID,
			"files_scanned":   metrics.FilesScanned,
			"files_added":     metrics.FilesAdded,
			"files_modified":  metrics.FilesModified,
			"files_deleted":   metrics.FilesDeleted,
			"files_unchanged": metrics.FilesUnchanged,
			"chunks_embedded": metrics.ChunksEmbedded,
			"chunks_kept":     metrics.ChunksKept,
			"chunks_total":    metrics.ChunksTotal,
			"duration_ms":     metrics.TotalDuration.Milliseconds(),
		})
	}

	return idx.materialize(cleanRoot, manifest, documents, stats, metrics)
}

func (idx *IncrementalIndexer) Load(ctx context.Context, root string) (*IndexState, error) {
	loadStart := time.Now()
	if idx == nil {
		return nil, fmt.Errorf("incremental indexer must not be nil")
	}
	if idx.Store == nil {
		return nil, fmt.Errorf("index store must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanRoot := filepath.Clean(root)
	repoID, err := CanonicalRepositoryID(cleanRoot)
	if err != nil {
		return nil, err
	}
	state, err := idx.Store.Load(ctx, repoID)
	if err != nil {
		return nil, fmt.Errorf("load persisted index: %w", err)
	}
	if state == nil {
		return nil, fmt.Errorf("%w for repository %q", ErrIndexNotFound, cleanRoot)
	}
	if err := ValidatePersistedIndex(repoID, state); err != nil {
		return nil, fmt.Errorf("load persisted index: %w", err)
	}
	fingerprint, err := idx.Config.Fingerprint()
	if err != nil {
		return nil, fmt.Errorf("load persisted index: %w", err)
	}
	if state.Manifest.IndexConfigFingerprint != fingerprint {
		return nil, fmt.Errorf(
			"%w: persisted fingerprint %q does not match current config fingerprint %q (re-index required)",
			ErrIndexConfigMismatch,
			state.Manifest.IndexConfigFingerprint,
			fingerprint,
		)
	}
	for _, doc := range state.Documents {
		if idx.Config.EmbeddingDimension > 0 && len(doc.Embedding) != idx.Config.EmbeddingDimension {
			return nil, fmt.Errorf(
				"%w: chunk %d embedding dimension %d does not match configured %d",
				ErrCorruptedIndex,
				doc.Chunk.ID,
				len(doc.Embedding),
				idx.Config.EmbeddingDimension,
			)
		}
		for _, v := range doc.Embedding {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf(
					"%w: chunk %d embedding contains non-finite value",
					ErrCorruptedIndex,
					doc.Chunk.ID,
				)
			}
		}
	}
	stats := IndexStats{FilesUnchanged: len(state.Manifest.Files), ChunksKept: len(state.Documents)}
	metrics := telemetry.IndexMetrics{
		StartTime:      loadStart,
		TotalDuration:  time.Since(loadStart),
		FilesUnchanged: len(state.Manifest.Files),
		ChunksKept:     len(state.Documents),
		ChunksTotal:    len(state.Documents),
	}
	return idx.materialize(cleanRoot, state.Manifest, state.Documents, stats, metrics)
}

func isUnchangedManifest(
	prev *PersistedIndex,
	changeSet *ChangeSet,
	stats IndexStats,
	fingerprint string,
	files map[string]ManifestFile,
) bool {
	if prev == nil || changeSet.FullReindex {
		return false
	}
	if stats.FilesAdded != 0 || stats.FilesModified != 0 || stats.FilesDeleted != 0 {
		return false
	}
	if (prev.Manifest.SchemaVersion != indexStorageVersionV1 && prev.Manifest.SchemaVersion != indexStorageVersionV2) || prev.Manifest.IndexConfigFingerprint != fingerprint {
		return false
	}
	if len(files) != len(prev.Manifest.Files) {
		return false
	}
	for path, meta := range files {
		prevMeta, ok := prev.Manifest.Files[path]
		if !ok {
			return false
		}
		if meta.Size != prevMeta.Size || !meta.ModTime.Equal(prevMeta.ModTime) || meta.SHA256 != prevMeta.SHA256 {
			return false
		}
		if len(meta.ChunkIDs) != len(prevMeta.ChunkIDs) {
			return false
		}
		for i := range meta.ChunkIDs {
			if meta.ChunkIDs[i] != prevMeta.ChunkIDs[i] {
				return false
			}
		}
	}
	return true
}

func (idx *IncrementalIndexer) materialize(
	root string,
	manifest RepositoryManifest,
	documents []CodeDocument,
	stats IndexStats,
	metrics telemetry.IndexMetrics,
) (*IndexState, error) {
	chunks := make([]CodeChunk, len(documents))
	for i, doc := range documents {
		chunks[i] = doc.Chunk
	}
	return &IndexState{
		Root:      root,
		Manifest:  manifest,
		Documents: documents,
		Chunks:    chunks,
		Stats:     stats,
		Metrics:   metrics,
	}, nil
}

func structNamesFromDocuments(byFile map[string][]CodeDocument) map[string]map[string]struct{} {
	names := make(map[string]map[string]struct{})
	for _, docs := range byFile {
		for _, doc := range docs {
			if doc.Chunk.Kind != ChunkKindStruct {
				continue
			}
			dir := filepath.ToSlash(filepath.Dir(doc.Chunk.SourceFile))
			if names[dir] == nil {
				names[dir] = make(map[string]struct{})
			}
			names[dir][doc.Chunk.Name] = struct{}{}
		}
	}
	return names
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

func mergeDocumentsByFile(byFile map[string][]CodeDocument) ([]CodeDocument, error) {
	paths := make([]string, 0, len(byFile))
	for path := range byFile {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	combined := make([]CodeDocument, 0)
	for _, path := range paths {
		docs := normalizeFileDocuments(byFile[path])
		offset := len(combined)
		for i := range docs {
			docs[i].Chunk.SourceFile = path
			docs[i].Chunk.ID += offset
			if docs[i].Chunk.ParentID != 0 {
				docs[i].Chunk.ParentID += offset
			}
		}
		combined = append(combined, docs...)
	}

	chunks := make([]CodeChunk, len(combined))
	for i, doc := range combined {
		chunks[i] = doc.Chunk
	}
	if err := resolveCrossFileParentIDs(chunks); err != nil {
		return nil, err
	}
	for i := range combined {
		combined[i].Chunk = chunks[i]
	}
	return combined, nil
}

func normalizeFileDocuments(docs []CodeDocument) []CodeDocument {
	sorted := append([]CodeDocument(nil), docs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Chunk.StartLine != sorted[j].Chunk.StartLine {
			return sorted[i].Chunk.StartLine < sorted[j].Chunk.StartLine
		}
		if sorted[i].Chunk.Name != sorted[j].Chunk.Name {
			return sorted[i].Chunk.Name < sorted[j].Chunk.Name
		}
		return sorted[i].Chunk.Kind < sorted[j].Chunk.Kind
	})
	oldToNew := make(map[int]int, len(sorted))
	out := make([]CodeDocument, len(sorted))
	for i, doc := range sorted {
		newID := i + 1
		oldToNew[doc.Chunk.ID] = newID
		doc.Chunk.ID = newID
		out[i] = doc
	}
	for i := range out {
		parentID := out[i].Chunk.ParentID
		if parentID == 0 {
			continue
		}
		if remapped, ok := oldToNew[parentID]; ok {
			out[i].Chunk.ParentID = remapped
		} else {
			out[i].Chunk.ParentID = 0
		}
	}
	return out
}
