package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

type testEmbedder struct{}

func (testEmbedder) Embed(string) ([]float64, error) {
	return []float64{1, 0, 0}, nil
}

func setupTestServerHandler(t *testing.T, bindHost, bindPort string) http.Handler {
	t.Helper()
	rootDir := t.TempDir()
	src := "package main\n\nfunc Hello() string { return \"hi\" }\n"
	if err := os.WriteFile(filepath.Join(rootDir, "hello.go"), []byte(src), 0o600); err != nil {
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
		Embedder: testEmbedder{},
		Store:    store,
	}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, testEmbedder{})
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	tools := agent.NewCodePilotTools(repo)
	return newServerHandler(rootDir, repo, tools, bindHost, bindPort)
}

func TestServerBrowserSecurity(t *testing.T) {
	handler := setupTestServerHandler(t, "127.0.0.1", "8080")

	t.Run("legitimate requests without Origin succeed and emit no permissive CORS", func(t *testing.T) {
		for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
			req := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("GET /api/workspace Host=%q status = %d, want 200", host, rec.Code)
			}
			if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
				t.Errorf("unexpected Access-Control-Allow-Origin header: %q", acao)
			}
		}

		req := httptest.NewRequest(http.MethodPost, "/api/tool", strings.NewReader(`{"name":"list_files","args":{}}`))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello.go") {
			t.Errorf("POST /api/tool without Origin = (%d, %q), want 200 with hello.go", rec.Code, rec.Body.String())
		}
	})

	t.Run("legitimate same-origin browser requests succeed", func(t *testing.T) {
		for _, tc := range []struct {
			host   string
			origin string
			ct     string
		}{
			{"127.0.0.1:8080", "http://127.0.0.1:8080", "application/json"},
			{"localhost:8080", "http://localhost:8080", "application/json; charset=utf-8"},
			{"[::1]:8080", "http://[::1]:8080", "application/json"},
		} {
			req := httptest.NewRequest(http.MethodPost, "/api/tool", strings.NewReader(`{"name":"list_files","args":{}}`))
			req.Host = tc.host
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", tc.ct)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("same-origin Host=%q Origin=%q CT=%q status = %d, want 200", tc.host, tc.origin, tc.ct, rec.Code)
			}
			if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
				t.Errorf("unexpected Access-Control-Allow-Origin: %q", acao)
			}
		}
	})

	t.Run("malicious or unexpected Origin headers are rejected", func(t *testing.T) {
		badOrigins := []string{
			"https://evil.example",
			"http://evil.example:8080",
			"http://localhost:3000",
			"http://127.0.0.1:9999",
			"http://127.0.0.1:8080.evil.example",
			"http://127.0.0.1:8080/path",
			"http://user@127.0.0.1:8080",
			"null",
			"not-a-url://",
		}
		for _, origin := range badOrigins {
			req := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("Origin=%q status = %d, want 403", origin, rec.Code)
			}
		}
	})

	t.Run("invalid Host headers and spoofed forwarded headers are rejected", func(t *testing.T) {
		badHosts := []string{
			"",
			"evil.example",
			"evil.example:8080",
			"rebind.attacker.test:8080",
			"localhost",
			"127.0.0.1",
			"127.0.0.1:9999",
			"127.0.0.1:8080@evil.example",
			"127.0.0.1:8080/foo",
		}
		for _, host := range badHosts {
			req := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
			req.Host = host
			req.Header.Set("X-Forwarded-Host", "127.0.0.1:8080")
			req.Header.Set("Forwarded", "host=127.0.0.1:8080")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("Host=%q (with spoofed forwarded headers) status = %d, want 403", host, rec.Code)
			}
		}
	})

	t.Run("missing or wrong Content-Type on POST endpoints returns 415", func(t *testing.T) {
		badTypes := []string{
			"",
			"text/plain",
			"text/plain; charset=utf-8",
			"application/x-www-form-urlencoded",
			"multipart/form-data; boundary=abc",
			"invalid/type;",
		}
		for _, endpoint := range []string{"/api/tool", "/api/agent"} {
			for _, ct := range badTypes {
				req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"name":"list_files","args":{}}`))
				req.Host = "127.0.0.1:8080"
				if ct != "" {
					req.Header.Set("Content-Type", ct)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnsupportedMediaType {
					t.Errorf("POST %s Content-Type=%q status = %d, want 415", endpoint, ct, rec.Code)
				}
			}
		}
	})
}

func TestServerBrowserSecurity_ExplicitNonLoopbackHost(t *testing.T) {
	handler := setupTestServerHandler(t, "10.0.0.5", "9090")

	okReq := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	okReq.Host = "10.0.0.5:9090"
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("Host=10.0.0.5:9090 status = %d, want 200", okRec.Code)
	}

	badReq := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	badReq.Host = "127.0.0.1:9090"
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("Host=127.0.0.1:9090 when bound to 10.0.0.5 status = %d, want 403", badRec.Code)
	}
}
