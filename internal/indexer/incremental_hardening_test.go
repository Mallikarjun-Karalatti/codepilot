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
	"sync/atomic"
	"testing"
	"time"
)

type taggedEmbedder struct {
	mu         sync.Mutex
	calls      []string
	active     int32
	maxActive  int32
	delay      time.Duration
	failOnSub  string
	nextTagVal float64
}

func (e *taggedEmbedder) Embed(text string) ([]float64, error) {
	cur := atomic.AddInt32(&e.active, 1)
	defer atomic.AddInt32(&e.active, -1)
	for {
		old := atomic.LoadInt32(&e.maxActive)
		if cur <= old || atomic.CompareAndSwapInt32(&e.maxActive, old, cur) {
			break
		}
	}

	if e.delay > 0 {
		time.Sleep(e.delay)
	}

	e.mu.Lock()
	e.calls = append(e.calls, text)
	fail := e.failOnSub != "" && strings.Contains(text, e.failOnSub)
	e.nextTagVal++
	tag := e.nextTagVal
	e.mu.Unlock()

	if fail {
		return nil, errors.New("simulated incremental embedding failure")
	}

	vec := make([]float64, 4)
	vec[0] = tag
	return vec, nil
}

func (e *taggedEmbedder) resetCalls() {
	e.mu.Lock()
	e.calls = nil
	e.mu.Unlock()
}

func (e *taggedEmbedder) calledTexts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func findDoc(docs []CodeDocument, sourceFile, name string) (CodeDocument, bool) {
	for _, doc := range docs {
		if doc.Chunk.SourceFile == sourceFile && doc.Chunk.Name == name {
			return doc, true
		}
	}
	return CodeDocument{}, false
}

func assertManifestMatchesDocuments(t *testing.T, state *IndexState) {
	t.Helper()
	docsByID := make(map[int]CodeDocument, len(state.Documents))
	for _, doc := range state.Documents {
		if _, dup := docsByID[doc.Chunk.ID]; dup {
			t.Fatalf("duplicate chunk ID %d in documents", doc.Chunk.ID)
		}
		docsByID[doc.Chunk.ID] = doc
	}

	referenced := make(map[int]struct{}, len(state.Documents))
	for path, meta := range state.Manifest.Files {
		for _, id := range meta.ChunkIDs {
			doc, ok := docsByID[id]
			if !ok {
				t.Fatalf("manifest file %q references missing chunk ID %d", path, id)
			}
			if doc.Chunk.SourceFile != path {
				t.Fatalf("chunk ID %d belongs to %q, referenced by manifest %q", id, doc.Chunk.SourceFile, path)
			}
			referenced[id] = struct{}{}
		}
	}
	if len(referenced) != len(state.Documents) {
		t.Fatalf("manifest references %d chunks, documents has %d", len(referenced), len(state.Documents))
	}
}

func TestIncrementalHardening_LifecycleScenarios(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	embedder := &taggedEmbedder{}
	cfg := DefaultIndexConfig()
	cfg.EmbeddingDimension = 4
	cfg.EmbedWorkers = 2
	cfg.ParseWorkers = 2

	idx := &IncrementalIndexer{
		Config:   cfg,
		Embedder: embedder,
		Store:    store,
	}

	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v", rel, err)
		}
		future := time.Now().Add(5 * time.Second)
		_ = os.Chtimes(full, future, future)
	}

	// Baseline: alpha.go (1 func), beta.go (2 funcs).
	write("alpha.go", "package main\n\nfunc Alpha() int { return 1 }\n")
	write("beta.go", "package main\n\nfunc BetaOne() {}\nfunc BetaTwo() {}\n")

	base, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("baseline Index() error = %v", err)
	}
	assertManifestMatchesDocuments(t, base)
	alphaBaseDoc, ok := findDoc(base.Documents, "alpha.go", "Alpha")
	if !ok {
		t.Fatal("alpha.go:Alpha missing from baseline")
	}

	// 1. No changes between indexing runs.
	embedder.resetCalls()
	noChange, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("no-change Index() error = %v", err)
	}
	if noChange.Stats.FilesAdded != 0 || noChange.Stats.FilesModified != 0 || noChange.Stats.FilesDeleted != 0 || noChange.Stats.FilesUnchanged != 2 {
		t.Fatalf("unexpected no-change stats: %+v", noChange.Stats)
	}
	if noChange.Stats.ChunksEmbedded != 0 || noChange.Stats.ChunksKept != 3 {
		t.Fatalf("expected 0 embedded and 3 kept on no-change run, got %+v", noChange.Stats)
	}
	if len(embedder.calledTexts()) != 0 {
		t.Fatalf("expected zero Embed calls on no-change run, got %v", embedder.calledTexts())
	}
	assertManifestMatchesDocuments(t, noChange)

	// 2. Adding a new file.
	embedder.resetCalls()
	write("gamma.go", "package main\n\nfunc Gamma() {}\n")
	afterAdd, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("add Index() error = %v", err)
	}
	if afterAdd.Stats.FilesAdded != 1 || afterAdd.Stats.FilesUnchanged != 2 || afterAdd.Stats.ChunksEmbedded != 1 || afterAdd.Stats.ChunksKept != 3 {
		t.Fatalf("unexpected add stats: %+v", afterAdd.Stats)
	}
	if got := embedder.calledTexts(); len(got) != 1 || !strings.Contains(got[0], "Gamma") {
		t.Fatalf("expected only Gamma embedded, got %v", got)
	}
	alphaAfterAdd, _ := findDoc(afterAdd.Documents, "alpha.go", "Alpha")
	if !reflect.DeepEqual(alphaAfterAdd.Embedding, alphaBaseDoc.Embedding) {
		t.Fatalf("unchanged alpha.go embedding was not reused: %v vs %v", alphaAfterAdd.Embedding, alphaBaseDoc.Embedding)
	}
	assertManifestMatchesDocuments(t, afterAdd)

	// 3. Modifying an existing file replaces old chunks without duplicating them.
	embedder.resetCalls()
	write("beta.go", "package main\n\nfunc BetaReplaced() int { return 42 }\n")
	afterMod, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("modify Index() error = %v", err)
	}
	if afterMod.Stats.FilesModified != 1 || afterMod.Stats.FilesUnchanged != 2 || afterMod.Stats.ChunksEmbedded != 1 || afterMod.Stats.ChunksKept != 2 {
		t.Fatalf("unexpected modify stats: %+v", afterMod.Stats)
	}
	if _, foundOld := findDoc(afterMod.Documents, "beta.go", "BetaOne"); foundOld {
		t.Fatal("stale chunk BetaOne remained after modifying beta.go")
	}
	if _, foundOld := findDoc(afterMod.Documents, "beta.go", "BetaTwo"); foundOld {
		t.Fatal("stale chunk BetaTwo remained after modifying beta.go")
	}
	if _, foundNew := findDoc(afterMod.Documents, "beta.go", "BetaReplaced"); !foundNew {
		t.Fatal("new chunk BetaReplaced missing after modifying beta.go")
	}
	if len(afterMod.Documents) != 3 {
		t.Fatalf("expected 3 total documents after replacing 2 chunks with 1, got %d", len(afterMod.Documents))
	}
	assertManifestMatchesDocuments(t, afterMod)

	// 4. Deleting a file removes it from index and manifest metadata.
	embedder.resetCalls()
	if err := os.Remove(filepath.Join(rootDir, "gamma.go")); err != nil {
		t.Fatalf("Remove(gamma.go) error = %v", err)
	}
	afterDel, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("delete Index() error = %v", err)
	}
	if afterDel.Stats.FilesDeleted != 1 || afterDel.Stats.FilesUnchanged != 2 || afterDel.Stats.ChunksEmbedded != 0 || afterDel.Stats.ChunksKept != 2 {
		t.Fatalf("unexpected delete stats: %+v", afterDel.Stats)
	}
	if _, exists := afterDel.Manifest.Files["gamma.go"]; exists {
		t.Fatal("deleted gamma.go still present in manifest.Files")
	}
	if _, exists := findDoc(afterDel.Documents, "gamma.go", "Gamma"); exists {
		t.Fatal("deleted gamma.go chunk still present in documents")
	}
	if len(embedder.calledTexts()) != 0 {
		t.Fatalf("expected zero Embed calls on delete, got %v", embedder.calledTexts())
	}
	assertManifestMatchesDocuments(t, afterDel)

	// 5. Renaming a file is classified as delete + add; old metadata removed, new indexed.
	embedder.resetCalls()
	if err := os.Rename(filepath.Join(rootDir, "beta.go"), filepath.Join(rootDir, "delta.go")); err != nil {
		t.Fatalf("Rename(beta.go -> delta.go) error = %v", err)
	}
	afterRename, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("rename Index() error = %v", err)
	}
	if afterRename.Stats.FilesDeleted != 1 || afterRename.Stats.FilesAdded != 1 || afterRename.Stats.FilesUnchanged != 1 {
		t.Fatalf("unexpected rename stats: %+v", afterRename.Stats)
	}
	if _, exists := afterRename.Manifest.Files["beta.go"]; exists {
		t.Fatal("old path beta.go still present in manifest.Files after rename")
	}
	if _, exists := afterRename.Manifest.Files["delta.go"]; !exists {
		t.Fatal("new path delta.go missing from manifest.Files after rename")
	}
	if _, exists := findDoc(afterRename.Documents, "beta.go", "BetaReplaced"); exists {
		t.Fatal("old beta.go chunk still present after rename")
	}
	if _, exists := findDoc(afterRename.Documents, "delta.go", "BetaReplaced"); !exists {
		t.Fatal("new delta.go chunk missing after rename")
	}
	assertManifestMatchesDocuments(t, afterRename)

	// Verify persisted state matches returned state.
	reloaded, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	assertManifestMatchesDocuments(t, reloaded)
	if len(reloaded.Documents) != 2 {
		t.Fatalf("reloaded documents = %d, want 2", len(reloaded.Documents))
	}
}

func TestIncrementalHardening_CrossFileRelationshipsRebuilt(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, err := NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	embedder := &taggedEmbedder{}
	cfg := DefaultIndexConfig()
	cfg.EmbeddingDimension = 4
	idx := &IncrementalIndexer{
		Config:   cfg,
		Embedder: embedder,
		Store:    store,
	}

	write := func(rel, content string, offset time.Duration) {
		t.Helper()
		full := filepath.Join(rootDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		ts := time.Now().Add(offset)
		_ = os.Chtimes(full, ts, ts)
	}

	write("pkg/methods.go", "package pkg\n\nfunc (s *Service) Run() {}\n", 0)
	write("pkg/types.go", "package pkg\n\ntype Service struct{}\n", 0)

	// Initial index: methods.go:Run links to types.go:Service.
	s1, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	svc1, ok := findDoc(s1.Documents, "pkg/types.go", "Service")
	if !ok {
		t.Fatal("Service missing in initial index")
	}
	run1, ok := findDoc(s1.Documents, "pkg/methods.go", "Run")
	if !ok {
		t.Fatal("Run missing in initial index")
	}
	if run1.Chunk.ParentID != svc1.Chunk.ID {
		t.Fatalf("initial Run.ParentID = %d, want Service.ID = %d", run1.Chunk.ParentID, svc1.Chunk.ID)
	}

	// Step A: Modify types.go so a new struct precedes Service (shifts Service.ID); methods.go is unchanged.
	embedder.resetCalls()
	write("pkg/types.go", "package pkg\n\ntype Helper struct{}\n\ntype Service struct{ ID int }\n", 5*time.Second)
	s2, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("modify-types Index() error = %v", err)
	}
	if s2.Stats.FilesModified != 1 || s2.Stats.FilesUnchanged != 1 {
		t.Fatalf("unexpected stats after types.go edit: %+v", s2.Stats)
	}
	for _, call := range embedder.calledTexts() {
		if strings.Contains(call, "Run") {
			t.Fatalf("unchanged method Run should not be re-embedded: %v", embedder.calledTexts())
		}
	}
	svc2, ok := findDoc(s2.Documents, "pkg/types.go", "Service")
	if !ok {
		t.Fatal("Service missing after types.go edit")
	}
	run2, ok := findDoc(s2.Documents, "pkg/methods.go", "Run")
	if !ok {
		t.Fatal("Run missing after types.go edit")
	}
	if run2.Chunk.ParentID != svc2.Chunk.ID || svc2.Chunk.ID == svc1.Chunk.ID {
		t.Fatalf("Run.ParentID = %d, want shifted Service.ID = %d (old %d)", run2.Chunk.ParentID, svc2.Chunk.ID, svc1.Chunk.ID)
	}
	if !reflect.DeepEqual(run2.Embedding, run1.Embedding) {
		t.Fatalf("unchanged Run embedding was not reused")
	}

	// Step B: Rename types.go -> models.go; unchanged methods.go re-links to models.go:Service.
	embedder.resetCalls()
	if err := os.Rename(filepath.Join(rootDir, "pkg/types.go"), filepath.Join(rootDir, "pkg/models.go")); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}
	s3, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("rename-types Index() error = %v", err)
	}
	svc3, ok := findDoc(s3.Documents, "pkg/models.go", "Service")
	if !ok {
		t.Fatal("models.go:Service missing after rename")
	}
	run3, _ := findDoc(s3.Documents, "pkg/methods.go", "Run")
	if run3.Chunk.ParentID != svc3.Chunk.ID {
		t.Fatalf("Run.ParentID = %d after rename, want models.go:Service.ID = %d", run3.Chunk.ParentID, svc3.Chunk.ID)
	}

	// Step C: Rename struct Service -> AppService in models.go; unchanged methods.go decouples cleanly to ParentID=0.
	embedder.resetCalls()
	write("pkg/models.go", "package pkg\n\ntype AppService struct{ ID int }\n", 15*time.Second)
	s4, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("rename-struct Index() error = %v", err)
	}
	run4, _ := findDoc(s4.Documents, "pkg/methods.go", "Run")
	if run4.Chunk.ParentID != 0 {
		t.Fatalf("Run.ParentID = %d after struct rename, want 0 (graceful decouple)", run4.Chunk.ParentID)
	}
	assertManifestMatchesDocuments(t, s4)

	reloaded, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	reloadedRun, _ := findDoc(reloaded.Documents, "pkg/methods.go", "Run")
	if reloadedRun.Chunk.ParentID != 0 {
		t.Fatalf("reloaded Run.ParentID = %d, want 0", reloadedRun.Chunk.ParentID)
	}
}

func TestIncrementalHardening_EmbeddingFailureAndBoundedConcurrency(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, err := NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	write := func(rel, content string, offset time.Duration) {
		t.Helper()
		full := filepath.Join(rootDir, rel)
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v", rel, err)
		}
		ts := time.Now().Add(offset)
		_ = os.Chtimes(full, ts, ts)
	}

	write("keep.go", "package main\n\nfunc Keep() {}\n", 0)
	write("modify.go", "package main\n\nfunc ModV1() {}\n", 0)
	write("delete.go", "package main\n\nfunc DeleteMe() {}\n", 0)

	cfg := DefaultIndexConfig()
	cfg.EmbeddingDimension = 4
	cfg.EmbedWorkers = 2
	cfg.ParseWorkers = 2

	healthy := &taggedEmbedder{delay: 10 * time.Millisecond}
	idx := &IncrementalIndexer{
		Config:   cfg,
		Embedder: healthy,
		Store:    store,
	}

	initial, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	if initial.Stats.ChunksEmbedded != 3 {
		t.Fatalf("initial ChunksEmbedded = %d, want 3", initial.Stats.ChunksEmbedded)
	}

	// Prepare a mixed incremental update: keep unchanged, modify 1, delete 1, add 4 (one fails to embed).
	write("modify.go", "package main\n\nfunc ModV2() {}\n", 5*time.Second)
	if err := os.Remove(filepath.Join(rootDir, "delete.go")); err != nil {
		t.Fatalf("Remove(delete.go) error = %v", err)
	}
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("new_%d.go", i)
		fn := fmt.Sprintf("NewFunc%d", i)
		if i == 3 {
			fn = "BoomFail"
		}
		write(name, fmt.Sprintf("package main\n\nfunc %s() {}\n", fn), 5*time.Second)
	}

	// Failing embedder must abort without persisting add/modify/delete changes.
	failing := &taggedEmbedder{delay: 10 * time.Millisecond, failOnSub: "BoomFail"}
	idx.Embedder = failing
	if _, err := idx.Index(ctx, rootDir); err == nil || !strings.Contains(err.Error(), "simulated incremental embedding failure") {
		t.Fatalf("expected embedding failure, got %v", err)
	}
	if max := atomic.LoadInt32(&failing.maxActive); max > 2 {
		t.Fatalf("embed concurrency exceeded bound of 2: maxActive = %d", max)
	}

	// Persisted index must still match initial state exactly.
	preserved, err := idx.Load(ctx, rootDir)
	if err != nil {
		t.Fatalf("Load() after embedding failure error = %v", err)
	}
	if len(preserved.Manifest.Files) != 3 || len(preserved.Documents) != 3 {
		t.Fatalf("persisted index mutated on failed update: files=%d docs=%d", len(preserved.Manifest.Files), len(preserved.Documents))
	}
	if _, ok := preserved.Manifest.Files["delete.go"]; !ok {
		t.Fatal("delete.go was prematurely removed despite failed incremental commit")
	}
	if _, ok := findDoc(preserved.Documents, "modify.go", "ModV1"); !ok {
		t.Fatal("modify.go:ModV1 lost despite failed incremental commit")
	}
	if _, ok := preserved.Manifest.Files["new_1.go"]; ok {
		t.Fatal("new_1.go was prematurely committed despite failed incremental commit")
	}

	// Retry with a healthy embedder (bounded to 2 workers) must succeed cleanly.
	healthy.resetCalls()
	atomic.StoreInt32(&healthy.maxActive, 0)
	idx.Embedder = healthy
	recovered, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("retry Index() error = %v", err)
	}
	if max := atomic.LoadInt32(&healthy.maxActive); max > 2 {
		t.Fatalf("retry embed concurrency exceeded bound of 2: maxActive = %d", max)
	}
	if recovered.Stats.FilesUnchanged != 1 || recovered.Stats.FilesModified != 1 || recovered.Stats.FilesDeleted != 1 || recovered.Stats.FilesAdded != 4 {
		t.Fatalf("unexpected retry stats: %+v", recovered.Stats)
	}
	if recovered.Stats.ChunksKept != 1 || recovered.Stats.ChunksEmbedded != 5 || len(recovered.Documents) != 6 {
		t.Fatalf("unexpected retry chunk counts: stats=%+v docs=%d", recovered.Stats, len(recovered.Documents))
	}
	assertManifestMatchesDocuments(t, recovered)
}
