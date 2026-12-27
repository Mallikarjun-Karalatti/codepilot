package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

type uiTestEmbedder struct{}

func (uiTestEmbedder) Embed(string) ([]float64, error) {
	return []float64{1, 0, 0}, nil
}

func setupTestUIHandler(t *testing.T) http.Handler {
	t.Helper()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "app.go"), []byte("package main\n\nfunc App() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store, err := indexer.NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	cfg := indexer.DefaultIndexConfig()
	cfg.EmbeddingDimension = 3
	idx := &indexer.IncrementalIndexer{
		Config:   cfg,
		Embedder: uiTestEmbedder{},
		Store:    store,
	}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, uiTestEmbedder{})
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	return newUIHandler(rootDir, repo, agent.NewCodePilotTools(repo), "127.0.0.1", "8080")
}

func TestUIBrowserSecurity(t *testing.T) {
	handler := setupTestUIHandler(t)

	// Legitimate localhost GET without Origin succeeds with no CORS header.
	req := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=app&k=5", nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/retrieve status = %d, want 200", rec.Code)
	}
	if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
		t.Errorf("unexpected Access-Control-Allow-Origin: %q", acao)
	}

	// DNS-rebinding Host with spoofed X-Forwarded-Host must be rejected.
	rebindReq := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
	rebindReq.Host = "rebind.evil:8080"
	rebindReq.Header.Set("X-Forwarded-Host", "127.0.0.1:8080")
	rebindRec := httptest.NewRecorder()
	handler.ServeHTTP(rebindRec, rebindReq)
	if rebindRec.Code != http.StatusForbidden {
		t.Errorf("rebind Host status = %d, want 403", rebindRec.Code)
	}

	// Cross-origin request must be rejected.
	originReq := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
	originReq.Host = "localhost:8080"
	originReq.Header.Set("Origin", "https://evil.example")
	originRec := httptest.NewRecorder()
	handler.ServeHTTP(originRec, originReq)
	if originRec.Code != http.StatusForbidden {
		t.Errorf("cross-origin status = %d, want 403", originRec.Code)
	}
}
