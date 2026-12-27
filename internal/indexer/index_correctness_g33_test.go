package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestIndexCorrectnessG33_LifecycleAndRepeatedStability(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	cfg := DefaultIndexConfig()
	cfg.IncludeTests = false
	embedder := &testEmbedderWithTracking{}
	idx := &IncrementalIndexer{Config: cfg, Embedder: embedder, Store: store}

	write := func(rel, content string, mtime time.Time) {
		t.Helper()
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", rel, err)
		}
		if err := os.Chtimes(full, mtime, mtime); err != nil {
			t.Fatalf("Chtimes(%s) error = %v", rel, err)
		}
	}

	t0 := time.Now().Add(-5 * time.Minute)
	write("pkg/types.go", "package pkg\n\ntype Service struct{ Name string }\n", t0)
	write("pkg/service.go", "package pkg\n\nfunc (s *Service) Run() string { return s.Name }\n", t0)
	write("pkg/service_test.go", "package pkg\n\nfunc TestIgnored() {}\n", t0)
	write("vendor/dep/dep.go", "package dep\n\nfunc IgnoredVendor() {}\n", t0)
	write(".git/fake.go", "package git\n\nfunc IgnoredGit() {}\n", t0)

	s1, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	if _, exists := s1.Manifest.Files["pkg/service_test.go"]; exists {
		t.Fatal("excluded test file entered manifest")
	}
	if _, exists := s1.Manifest.Files["vendor/dep/dep.go"]; exists {
		t.Fatal("excluded vendor file entered manifest")
	}
	if _, exists := s1.Manifest.Files[".git/fake.go"]; exists {
		t.Fatal("excluded .git file entered manifest")
	}

	// Repeated indexing on unchanged repo produces identical results with zero re-embedding.
	embedBefore := len(embedder.calls)
	sRepeat, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("repeat Index() error = %v", err)
	}
	if len(embedder.calls) != embedBefore {
		t.Fatalf("repeat run re-embedded %d chunks", len(embedder.calls)-embedBefore)
	}
	if !reflect.DeepEqual(s1.Chunks, sRepeat.Chunks) {
		t.Fatalf("repeat run changed chunks:\nfirst=%+v\nsecond=%+v", s1.Chunks, sRepeat.Chunks)
	}
	if !reflect.DeepEqual(s1.Manifest, sRepeat.Manifest) {
		t.Fatalf("repeat run changed manifest:\nfirst=%+v\nsecond=%+v", s1.Manifest, sRepeat.Manifest)
	}

	// Add, modify, delete, and rename.
	t1 := t0.Add(time.Minute)
	write("pkg/added.go", "package pkg\n\nfunc AddedHelper() {}\n", t1)
	write("pkg/service.go", "package pkg\n\nfunc (s *Service) Execute() string { return s.Name }\n", t1)
	if err := os.Rename(
		filepath.Join(rootDir, "pkg", "added.go"),
		filepath.Join(rootDir, "pkg", "renamed.go"),
	); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}
	write("pkg/obsolete.go", "package pkg\n\nfunc ObsoleteFunc() {}\n", t1)
	if _, err := idx.Index(ctx, rootDir); err != nil {
		t.Fatalf("mid Index() error = %v", err)
	}
	if err := os.Remove(filepath.Join(rootDir, "pkg", "obsolete.go")); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}

	final, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("final Index() error = %v", err)
	}
	for _, chunk := range final.Chunks {
		if chunk.Name == "Run" || chunk.Name == "ObsoleteFunc" {
			t.Fatalf("stale chunk %q survived modify/delete", chunk.Name)
		}
		if chunk.SourceFile == "pkg/added.go" || chunk.SourceFile == "pkg/obsolete.go" {
			t.Fatalf("stale source file %q survived rename/delete", chunk.SourceFile)
		}
	}
	if _, ok := final.Manifest.Files["pkg/renamed.go"]; !ok {
		t.Fatalf("expected renamed file in manifest, got %+v", final.Manifest.Files)
	}
	assertManifestMatchesDocuments(t, final)
}

func TestIndexCorrectnessG33_SymlinkConfinementAndTOCTOURefusal(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	storeDir := t.TempDir()

	inRepoFile := filepath.Join(rootDir, "real.go")
	if err := os.WriteFile(inRepoFile, []byte("package main\n\nfunc Real() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(real.go) error = %v", err)
	}
	if err := os.Symlink("real.go", filepath.Join(rootDir, "inrepo_link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "outside.go")
	if err := os.WriteFile(outsideFile, []byte("package main\n\nfunc OutsideSecret() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(outside.go) error = %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "escape_link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}

	state, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	if _, ok := state.Manifest.Files["escape_link.go"]; ok {
		t.Fatal("escaping symlink must not be indexed")
	}
	if _, ok := state.Manifest.Files["inrepo_link.go"]; !ok {
		t.Fatal("expected in-repository symlink to be indexed")
	}

	// Simulate TOCTOU: regular file is swapped to an escaping symlink after Scan(),
	// right before readFileSnapshotInRoot opens it. os.OpenRoot must reject it.
	swapTarget := filepath.Join(rootDir, "swap.go")
	if err := os.WriteFile(swapTarget, []byte("package main\n\nfunc Swap() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(swap.go) error = %v", err)
	}
	swappedIdx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: &testEmbedderWithTracking{},
		Store:    store,
		hooks: &indexTestHooks{
			onFileRead: func(fullPath string) {
				if filepath.Base(fullPath) == "swap.go" {
					_ = os.Remove(fullPath)
					_ = os.Symlink(outsideFile, fullPath)
				}
			},
		},
	}
	if _, err := swappedIdx.Index(ctx, rootDir); err == nil {
		t.Fatal("expected readFileSnapshotInRoot to reject file swapped to escaping symlink")
	}
}

func TestIndexCorrectnessG33_MalformedZeroByteAndUnreadablePreserveIndex(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	repoID, err := CanonicalRepositoryID(rootDir)
	if err != nil {
		t.Fatalf("CanonicalRepositoryID() error = %v", err)
	}

	// Valid package-only file (0 declarations) succeeds and is tracked with 0 chunks.
	if err := os.WriteFile(filepath.Join(rootDir, "doc.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(doc.go) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\n\nfunc Valid() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(main.go) error = %v", err)
	}
	idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}
	initial, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("initial Index() error = %v", err)
	}
	if _, ok := initial.Manifest.Files["doc.go"]; !ok {
		t.Fatal("expected package-only doc.go tracked in manifest")
	}
	indexPath := filepath.Join(storeDir, repoID, "index.json")
	beforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile(index.json) error = %v", err)
	}

	// 1. Malformed Go preserves prior index byte-for-byte.
	brokenPath := filepath.Join(rootDir, "broken.go")
	if err := os.WriteFile(brokenPath, []byte("package main\n\nfunc Broken( {\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(broken.go) error = %v", err)
	}
	if _, err := idx.Index(ctx, rootDir); err == nil {
		t.Fatal("expected parse error for malformed Go")
	}
	afterMalformed, _ := os.ReadFile(indexPath)
	if !bytes.Equal(beforeBytes, afterMalformed) {
		t.Fatal("malformed Go run modified previously valid index.json")
	}
	_ = os.Remove(brokenPath)

	// 2. Truly empty 0-byte .go file fails parsing and preserves prior index byte-for-byte.
	emptyPath := filepath.Join(rootDir, "empty.go")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(empty.go) error = %v", err)
	}
	if _, err := idx.Index(ctx, rootDir); err == nil {
		t.Fatal("expected parse error for 0-byte .go file")
	}
	afterEmpty, _ := os.ReadFile(indexPath)
	if !bytes.Equal(beforeBytes, afterEmpty) {
		t.Fatal("empty .go file run modified previously valid index.json")
	}
	_ = os.Remove(emptyPath)

	// 3. Deterministic unreadable file failure via legacy FileHasher error
	//    (independent of OS user/root permissions).
	unreadableErr := errors.New("deterministic read failure")
	unreadableIdx := &IncrementalIndexer{
		Config:   DefaultIndexConfig(),
		Embedder: &testEmbedderWithTracking{},
		Hasher:   g33ErrorHasher{err: unreadableErr},
		Store:    store,
	}
	if err := os.WriteFile(filepath.Join(rootDir, "new.go"), []byte("package main\n\nfunc NewFunc() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(new.go) error = %v", err)
	}
	if _, err := unreadableIdx.Index(ctx, rootDir); !errors.Is(err, unreadableErr) {
		t.Fatalf("expected deterministic read/hash failure %v, got %v", unreadableErr, err)
	}
	afterUnreadable, _ := os.ReadFile(indexPath)
	if !bytes.Equal(beforeBytes, afterUnreadable) {
		t.Fatal("unreadable/hash failure run modified previously valid index.json")
	}
}

type g33ErrorHasher struct {
	err error
}

func (h g33ErrorHasher) HashFile(context.Context, string) (string, error) {
	return "", h.err
}

func TestIndexCorrectnessG33_GoSyntaxFilenamesAndLargeFile(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	store, err := NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}

	// Generics, build tags, nested declarations, non-struct receiver, unusual filenames.
	files := map[string]string{
		"generics.go": `package main

type Box[T any] struct { Value T }
func (b *Box[T]) Get() T { return b.Value }
type Pair[K comparable, V any] struct { Key K; Val V }
func (p Pair[K, V]) First() K { return p.Key }
func Identity[T any](v T) T { return v }
`,
		"tag_linux.go":  "//go:build linux\n\npackage main\n\nfunc PlatformLinux() string { return \"linux\" }\n",
		"tag_darwin.go": "//go:build darwin\n\npackage main\n\nfunc PlatformDarwin() string { return \"darwin\" }\n",
		"nested.go": `package main

func Outer() int {
	type Local struct { X int }
	fn := func(l Local) int { return l.X }
	return fn(Local{X: 7})
}
`,
		"nonstruct.go": `package main

type MyInt int

func (m MyInt) String() string { return "myint" }
`,
		"space name.go": "package main\n\nfunc SpaceNamed() {}\n",
		"café.go":       "package main\n\nfunc UnicodeNamed() {}\n",
		".hidden.go":    "package main\n\nfunc HiddenNamed() {}\n",
		"multi.gen.go":  "package main\n\nfunc MultiDotNamed() {}\n",
	}

	// Large valid Go source file (250 functions).
	var largeBuf strings.Builder
	largeBuf.WriteString("package main\n\n")
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&largeBuf, "func LargeFn%03d() int {\n\treturn %d\n}\n\n", i, i)
	}
	files["large.go"] = largeBuf.String()

	for rel, src := range files {
		if err := os.WriteFile(filepath.Join(rootDir, rel), []byte(src), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", rel, err)
		}
	}

	// Document standalone CodeChunker behavior for non-struct receiver.
	if _, err := (&CodeChunker{}).Chunk("nonstruct.go", files["nonstruct.go"]); err == nil {
		t.Fatal("expected standalone CodeChunker error for non-struct receiver (documented limitation)")
	}

	idx := &IncrementalIndexer{Config: DefaultIndexConfig(), Embedder: &testEmbedderWithTracking{}, Store: store}
	state, err := idx.Index(ctx, rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}

	seenNames := make(map[string]CodeChunk)
	for _, c := range state.Chunks {
		seenNames[c.Name] = c
		src := files[c.SourceFile]
		lines := strings.Split(src, "\n")
		if c.StartLine < 1 || c.EndLine < c.StartLine || c.EndLine > len(lines) {
			t.Fatalf("invalid line range for %s in %s: %d..%d (file lines=%d)",
				c.Name, c.SourceFile, c.StartLine, c.EndLine, len(lines))
		}
		if strings.TrimSpace(c.Text) == "" {
			t.Fatalf("empty chunk text for %s in %s", c.Name, c.SourceFile)
		}
	}

	for _, want := range []string{
		"Box", "Get", "Pair", "First", "Identity",
		"PlatformLinux", "PlatformDarwin",
		"Outer", "String",
		"SpaceNamed", "UnicodeNamed", "HiddenNamed", "MultiDotNamed",
		"LargeFn000", "LargeFn249",
	} {
		if _, ok := seenNames[want]; !ok {
			t.Errorf("expected chunk %q in index", want)
		}
	}
	if _, hasLocal := seenNames["Local"]; hasLocal {
		t.Error("nested local struct should remain inside Outer chunk, not extracted separately")
	}
	if m := seenNames["String"]; m.ParentName != "MyInt" || m.ParentID != 0 {
		t.Errorf("non-struct receiver method String = %+v, want ParentName=MyInt ParentID=0", m)
	}
	if g := seenNames["Get"]; g.ParentName != "Box" || g.ParentID == 0 {
		t.Errorf("generic receiver method Get = %+v, want linked ParentID for Box", g)
	}
	assertManifestMatchesDocuments(t, state)
}
