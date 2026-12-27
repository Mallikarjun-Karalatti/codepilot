package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
)

type stubIndexStore struct {
	loadErr   error
	loadState *indexer.PersistedIndex
	commits   int
}

func (s *stubIndexStore) Load(_ context.Context, _ string) (*indexer.PersistedIndex, error) {
	return s.loadState, s.loadErr
}

func (s *stubIndexStore) Commit(_ context.Context, _ string, _ *indexer.PersistedIndex) error {
	s.commits++
	return nil
}

func TestServerTrailingJSONRejection(t *testing.T) {
	handler := setupTestServerHandler(t, "127.0.0.1", "8080")

	toolCases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"valid json", `{"name":"list_files","args":{}}`, http.StatusOK},
		{"valid json with trailing whitespace", `{"name":"list_files","args":{}}   ` + "\n\t", http.StatusOK},
		{"trailing object", `{"name":"list_files","args":{}}{"extra":1}`, http.StatusBadRequest},
		{"trailing scalar", `{"name":"list_files","args":{}} 123`, http.StatusBadRequest},
		{"trailing string", `{"name":"list_files","args":{}} "x"`, http.StatusBadRequest},
	}
	for _, tc := range toolCases {
		t.Run("tool_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/tool", strings.NewReader(tc.body))
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("POST /api/tool %s status = %d, want %d (body=%q)", tc.name, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}

	// For /api/agent, empty goal passes decodeStrictJSON (then fails Run with 500 rather than 400),
	// proving trailing whitespace passes decoding while trailing tokens fail with 400.
	agentCases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"valid json accepted by decoder", `{"goal":""}`, http.StatusInternalServerError},
		{"trailing whitespace accepted by decoder", `{"goal":""}  ` + "\n", http.StatusInternalServerError},
		{"trailing object rejected", `{"goal":""}{"goal":"two"}`, http.StatusBadRequest},
		{"trailing scalar rejected", `{"goal":""} true`, http.StatusBadRequest},
	}
	for _, tc := range agentCases {
		t.Run("agent_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/agent", strings.NewReader(tc.body))
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("POST /api/agent %s status = %d, want %d (body=%q)", tc.name, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestServerStartupLoadOrIndex(t *testing.T) {
	ctx := context.Background()

	t.Run("missing index auto-indexes repository", func(t *testing.T) {
		rootDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\nfunc Main() {}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		store := &stubIndexStore{loadState: nil, loadErr: nil}
		cfg := indexer.DefaultIndexConfig()
		cfg.EmbeddingDimension = 3
		idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: testEmbedder{}, Store: store}

		state, err := loadOrIndexRepository(ctx, idx, rootDir)
		if err != nil {
			t.Fatalf("loadOrIndexRepository() error = %v", err)
		}
		if len(state.Documents) != 1 || store.commits != 1 {
			t.Fatalf("expected 1 document and 1 commit, got docs=%d commits=%d", len(state.Documents), store.commits)
		}
	})

	t.Run("successful load does not re-index", func(t *testing.T) {
		rootDir := t.TempDir()
		repoID, _ := indexer.CanonicalRepositoryID(rootDir)
		cfg := indexer.DefaultIndexConfig()
		cfg.EmbeddingDimension = 3
		fp, err := cfg.Fingerprint()
		if err != nil {
			t.Fatalf("Fingerprint() error = %v", err)
		}
		store := &stubIndexStore{
			loadState: &indexer.PersistedIndex{
				Manifest:  indexer.RepositoryManifest{SchemaVersion: 1, RepositoryID: repoID, IndexConfigFingerprint: fp},
				Documents: []indexer.CodeDocument{{Chunk: indexer.CodeChunk{ID: 1, Name: "Existing"}, Embedding: []float64{1, 0, 0}}},
			},
		}
		idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: testEmbedder{}, Store: store}
		state, err := loadOrIndexRepository(ctx, idx, rootDir)
		if err != nil {
			t.Fatalf("loadOrIndexRepository() error = %v", err)
		}
		if len(state.Documents) != 1 || state.Documents[0].Chunk.Name != "Existing" || store.commits != 0 {
			t.Fatalf("unexpected state/commits: docs=%+v commits=%d", state.Documents, store.commits)
		}
	})

	t.Run("config mismatch fails closed without indexing", func(t *testing.T) {
		rootDir := t.TempDir()
		repoID, _ := indexer.CanonicalRepositoryID(rootDir)
		cfg := indexer.DefaultIndexConfig()
		store := &stubIndexStore{
			loadState: &indexer.PersistedIndex{
				Manifest:  indexer.RepositoryManifest{SchemaVersion: 1, RepositoryID: repoID, IndexConfigFingerprint: "different-fp"},
				Documents: []indexer.CodeDocument{{Chunk: indexer.CodeChunk{ID: 1, Name: "Existing"}}},
			},
		}
		idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: testEmbedder{}, Store: store}
		if _, err := loadOrIndexRepository(ctx, idx, rootDir); !errors.Is(err, indexer.ErrIndexConfigMismatch) {
			t.Fatalf("expected ErrIndexConfigMismatch, got %v", err)
		}
		if store.commits != 0 {
			t.Fatalf("config mismatch must not trigger indexing (commits=%d)", store.commits)
		}
	})

	t.Run("corrupted index fails closed without indexing", func(t *testing.T) {
		rootDir := t.TempDir()
		store := &stubIndexStore{loadErr: indexer.ErrCorruptedIndex}
		idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: testEmbedder{}, Store: store}

		if _, err := loadOrIndexRepository(ctx, idx, rootDir); !errors.Is(err, indexer.ErrCorruptedIndex) {
			t.Fatalf("expected ErrCorruptedIndex, got %v", err)
		}
		if store.commits != 0 {
			t.Fatalf("corrupted index must not trigger indexing (commits=%d)", store.commits)
		}
	})

	t.Run("permission or io error fails without indexing", func(t *testing.T) {
		rootDir := t.TempDir()
		permErr := os.ErrPermission
		store := &stubIndexStore{loadErr: permErr}
		idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: testEmbedder{}, Store: store}

		if _, err := loadOrIndexRepository(ctx, idx, rootDir); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("expected os.ErrPermission, got %v", err)
		}
		if store.commits != 0 {
			t.Fatalf("permission/IO error must not trigger indexing (commits=%d)", store.commits)
		}
	})
}

func TestServerToolStatusClassification(t *testing.T) {
	handler := setupTestServerHandler(t, "127.0.0.1", "8080")

	// Client input errors -> 400 with safe message.
	for _, body := range []string{
		`{"name":"unknown_tool","args":{}}`,
		`{"name":"read_file","args":{"path":"../secret.txt"}}`,
		`{"name":"search_code","args":{"query":"hello","limit":0}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/tool", strings.NewReader(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/tool %s status = %d, want 400", body, rec.Code)
		}
		if strings.TrimSpace(rec.Body.String()) != "invalid tool request" {
			t.Errorf("unexpected 400 body: %q", rec.Body.String())
		}
	}

	// Internal failure (uninitialized tools) -> 500 with safe generic message (no internal details).
	brokenHandler := newServerHandler(t.TempDir(), nil, agent.NewCodePilotTools(nil), "127.0.0.1", "8080")
	req := httptest.NewRequest(http.MethodPost, "/api/tool", strings.NewReader(`{"name":"list_files","args":{}}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	brokenHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("internal tool error status = %d, want 500 (body=%q)", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != "tool execution failed" {
		t.Fatalf("unexpected 500 body: %q", rec.Body.String())
	}
}
