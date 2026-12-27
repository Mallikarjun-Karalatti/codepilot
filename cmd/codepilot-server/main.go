package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
	"codepilot/internal/telemetry"
)

const (
	maxHTTPRequestBodyBytes = 1 << 20
	maxRetrieveLimit        = 25
)

func main() {
	host := flag.String("host", "127.0.0.1", "Host interface to bind for HTTP API & Web Console")
	port := flag.String("port", "8080", "Port to listen on for HTTP API & Web Console")
	mcpMode := flag.Bool("mcp", false, "Run Model Context Protocol (MCP) server over stdio")
	verbose := flag.Bool("verbose", false, "Enable verbose structured JSON logging")
	flag.Parse()

	args := flag.Args()
	repoPath := "."
	if len(args) > 0 {
		repoPath = args[0]
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing index store: %v\n", err)
		os.Exit(1)
	}

	config := indexer.DefaultIndexConfig()
	var logger telemetry.StructuredLogger
	if *verbose {
		logger = telemetry.NewJSONLogger(os.Stderr)
	}

	idx := &indexer.IncrementalIndexer{
		Config:   config,
		Embedder: agent.NewEmbeddingClient("http://localhost:11434", config.EmbeddingModel),
		Hasher:   &indexer.SHA256FileHasher{},
		Store:    store,
		Scanner:  &indexer.RepositoryScanner{Options: config.ScannerOptions()},
		Logger:   logger,
	}

	state, err := loadOrIndexRepository(ctx, idx, repoPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing repository: %v\n", err)
		os.Exit(1)
	}

	tools := agent.NewCodePilotTools(repo)
	tools.Metrics = telemetry.NewRuntimeMetrics(0)

	if *mcpMode {
		server := agent.NewMCPServer(tools)
		fmt.Fprintf(os.Stderr, "CodePilot MCP Server running on stdio for %q...\n", repoPath)
		if err := server.Serve(ctx, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "MCP server exited: %v\n", err)
			os.Exit(1)
		}
		return
	}

	handler := newServerHandler(repoPath, repo, tools, *host, *port)

	addr := net.JoinHostPort(*host, *port)
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      130 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("CodePilot Server listening on http://%s for repository %s\n", addr, repoPath)
		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "Server shutdown error: %v\n", err)
			os.Exit(1)
		}
	}
}

func loadOrIndexRepository(ctx context.Context, idx *indexer.IncrementalIndexer, repoPath string) (*indexer.IndexState, error) {
	state, err := idx.Load(ctx, repoPath)
	if err == nil {
		return state, nil
	}
	if errors.Is(err, indexer.ErrCorruptedIndex) {
		return nil, fmt.Errorf("persisted index for %q is corrupted: %w", repoPath, err)
	}
	if !errors.Is(err, indexer.ErrIndexNotFound) {
		return nil, fmt.Errorf("failed to load persisted index for %q: %w", repoPath, err)
	}
	fmt.Printf("Index not found for %q. Auto-indexing now...\n", repoPath)
	state, err = idx.Index(ctx, repoPath)
	if err != nil {
		return nil, fmt.Errorf("error indexing repository %q: %w", repoPath, err)
	}
	fmt.Printf("Indexing complete: %d chunks indexed.\n", len(state.Documents))
	return state, nil
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxHTTPRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON object")
	}
	return nil
}

func sanitizeRepositoryID(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "repository"
	}
	cleaned := filepath.Clean(trimmed)
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) || strings.ContainsAny(base, `/\`) {
		return "repository"
	}
	return base
}

func buildStatsPayload(repoPath string, repo *retrieval.IndexedRepository, metrics *telemetry.RuntimeMetrics) map[string]any {
	snap := metrics.Snapshot()
	var filesScanned, chunksEmbedded, filesUnchanged *int
	var indexingTimeMs *float64
	var filesIndexed, chunksTotal *int
	if repo != nil {
		fi := len(repo.Manifest.Files)
		ct := len(repo.Chunks)
		filesIndexed = &fi
		chunksTotal = &ct
		if repo.Stats.FilesScanned > 0 {
			fs := repo.Stats.FilesScanned
			ce := repo.Stats.ChunksEmbedded
			fu := repo.Stats.FilesUnchanged
			filesScanned = &fs
			chunksEmbedded = &ce
			filesUnchanged = &fu
			if repo.Metrics.TotalDuration > 0 {
				ms := float64(repo.Metrics.TotalDuration) / float64(time.Millisecond)
				indexingTimeMs = &ms
			}
		}
	}
	return map[string]any{
		"repositoryId":   sanitizeRepositoryID(repoPath),
		"filesScanned":   filesScanned,
		"chunksEmbedded": chunksEmbedded,
		"filesUnchanged": filesUnchanged,
		"filesIndexed":   filesIndexed,
		"chunksTotal":    chunksTotal,
		"indexingTimeMs": indexingTimeMs,
		"indexSizeBytes": nil,
		"sampleCount":    snap.Retrieval.SampleCount,
		"p50LatencyMs":   snap.Retrieval.P50LatencyMs,
		"p95LatencyMs":   snap.Retrieval.P95LatencyMs,
		"p99LatencyMs":   snap.Retrieval.P99LatencyMs,
		"requests":       snap.Requests,
		"retrieval":      snap.Retrieval,
		"agent":          snap.Agent,
		"tools":          snap.Tools,
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func httpMetricsMiddleware(next http.Handler, metrics *telemetry.RuntimeMetrics) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/stats" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		d := time.Since(start)
		metrics.RecordHTTPRequest(d, rec.status)
		if r.URL.Path == "/api/retrieve" {
			metrics.RecordRetrievalRequest(d, rec.status)
		}
	})
}

func newServerHandler(repoPath string, repo *retrieval.IndexedRepository, tools *agent.CodePilotTools, bindHost, bindPort string) http.Handler {
	var metrics *telemetry.RuntimeMetrics
	if tools != nil && tools.Metrics != nil {
		metrics = tools.Metrics
	} else {
		metrics = telemetry.NewRuntimeMetrics(0)
		if tools != nil {
			tools.Metrics = metrics
		}
	}
	mux := http.NewServeMux()

	// 1. Workspace API
	mux.HandleFunc("/api/workspace", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		type fileInfo struct {
			Path        string              `json:"path"`
			SymbolCount int                 `json:"symbolCount"`
			Chunks      []indexer.CodeChunk `json:"chunks"`
		}
		filesMap := make(map[string][]indexer.CodeChunk)
		for _, c := range repo.Chunks {
			filesMap[c.SourceFile] = append(filesMap[c.SourceFile], c)
		}
		var files []fileInfo
		for path, chunks := range filesMap {
			files = append(files, fileInfo{
				Path:        path,
				SymbolCount: len(chunks),
				Chunks:      chunks,
			})
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"files": files}); err != nil {
			fmt.Fprintf(os.Stderr, "workspace encode error: %v\n", err)
		}
	})

	// 2. Stats API
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(buildStatsPayload(repoPath, repo, metrics)); err != nil {
			fmt.Fprintf(os.Stderr, "stats encode error: %v\n", err)
		}
	})

	// 3. Retrieval API
	mux.HandleFunc("/api/retrieve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query().Get("q")
		kStr := r.URL.Query().Get("k")
		k := 5
		if n, err := strconv.Atoi(kStr); err == nil && n > 0 {
			k = n
		}
		if k > maxRetrieveLimit {
			k = maxRetrieveLimit
		}
		res, err := tools.SearchCode(q, k)
		if err != nil {
			fmt.Fprintf(os.Stderr, "retrieve error: %v\n", err)
			http.Error(w, "retrieval failed", http.StatusInternalServerError)
			return
		}
		type searchChunk struct {
			Name       string `json:"name"`
			Kind       string `json:"kind"`
			ParentName string `json:"parentName,omitempty"`
			SourceFile string `json:"sourceFile"`
			StartLine  int    `json:"startLine"`
			EndLine    int    `json:"endLine"`
			Text       string `json:"text"`
		}
		type searchResultItem struct {
			Chunk         searchChunk `json:"chunk"`
			CombinedScore float64     `json:"combinedScore"`
			SemanticScore float64     `json:"semanticScore"`
			LexicalScore  float64     `json:"lexicalScore"`
		}
		items := make([]searchResultItem, len(res))
		for i, c := range res {
			items[i] = searchResultItem{
				Chunk: searchChunk{
					Name:       c.Name,
					Kind:       string(c.Kind),
					ParentName: c.ParentName,
					SourceFile: c.SourceFile,
					StartLine:  c.StartLine,
					EndLine:    c.EndLine,
					Text:       c.Text,
				},
				CombinedScore: c.Score,
				SemanticScore: c.Score,
				LexicalScore:  c.Score * 500,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"results": items}); err != nil {
			fmt.Fprintf(os.Stderr, "retrieve encode error: %v\n", err)
		}
	})

	// 4. Agent Endpoint
	mux.HandleFunc("/api/agent", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasJSONContentType(r) {
			http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
			return
		}
		var req struct {
			Goal string `json:"goal"`
		}
		if err := decodeStrictJSON(w, r, &req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		llm := agent.NewLLMClient("http://localhost:11434", "qwen3:8b")
		llm.HTTPClient = &http.Client{Timeout: 120 * time.Second}
		agentInstance := agent.NewCodePilotAgent(tools, llm)
		agentInstance.Metrics = metrics
		result, err := agentInstance.Run(r.Context(), req.Goal)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent error: %v\n", err)
			http.Error(w, "agent execution failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			fmt.Fprintf(os.Stderr, "agent encode error: %v\n", err)
		}
	})

	// 5. Tool Endpoint
	mux.HandleFunc("/api/tool", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasJSONContentType(r) {
			http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
			return
		}
		var req struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		}
		if err := decodeStrictJSON(w, r, &req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		result, err := tools.ExecuteTool(req.Name, req.Args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tool error (%s): %v\n", req.Name, err)
			if errors.Is(err, agent.ErrInvalidToolInput) {
				http.Error(w, "invalid tool request", http.StatusBadRequest)
				return
			}
			http.Error(w, "tool execution failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"output": result}); err != nil {
			fmt.Fprintf(os.Stderr, "tool encode error: %v\n", err)
		}
	})

	// 6. Static UI Assets
	distCandidates := []string{
		"web/dist",
		"../web/dist",
		filepath.Join(filepath.Dir(os.Args[0]), "web", "dist"),
	}
	distDir := ""
	for _, cand := range distCandidates {
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			distDir = cand
			break
		}
	}

	if distDir != "" {
		mux.Handle("/", http.FileServer(http.Dir(distDir)))
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!DOCTYPE html><html><body style="font-family:sans-serif;padding:2rem;background:#0f172a;color:#fff"><h2>CodePilot Server Daemon Running</h2><p>Web UI available after running <code>cd web && npm run build</code></p></body></html>`)
		})
	}

	return browserSecurityMiddleware(httpMetricsMiddleware(mux, metrics), bindHost, bindPort)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func allowedHostSet(bindHost string) map[string]struct{} {
	allowed := make(map[string]struct{})
	h := strings.ToLower(strings.TrimSpace(bindHost))
	if h == "" || isLoopbackHost(h) {
		allowed["127.0.0.1"] = struct{}{}
		allowed["localhost"] = struct{}{}
		allowed["::1"] = struct{}{}
		return allowed
	}
	if h != "0.0.0.0" && h != "::" {
		allowed[h] = struct{}{}
	}
	return allowed
}

func parseHostAndPort(rawHost, defaultPort string) (host, port string, ok bool) {
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" || strings.ContainsAny(trimmed, "/\\?#@ \t\r\n") {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		if h == "" || p == "" {
			return "", "", false
		}
		return strings.ToLower(h), p, true
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := trimmed[1 : len(trimmed)-1]
		if net.ParseIP(inner) == nil {
			return "", "", false
		}
		return strings.ToLower(inner), defaultPort, true
	}
	if strings.Contains(trimmed, ":") {
		return "", "", false
	}
	return strings.ToLower(trimmed), defaultPort, true
}

func isAllowedHostHeader(rawHost string, allowed map[string]struct{}, bindPort string) bool {
	if rawHost == "" || bindPort == "" {
		return false
	}
	h, p, ok := parseHostAndPort(rawHost, "80")
	if !ok || p != bindPort {
		return false
	}
	if len(allowed) == 0 {
		// Wildcard bind (e.g. 0.0.0.0 / ::) explicitly opted in by operator:
		// still require syntactically valid host matching the listener port.
		return true
	}
	_, match := allowed[h]
	return match
}

func isAllowedOriginHeader(rawOrigin string, allowed map[string]struct{}, bindPort string) bool {
	trimmed := strings.TrimSpace(rawOrigin)
	if trimmed == "" {
		return true
	}
	if strings.EqualFold(trimmed, "null") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" {
		return false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	defaultPort := "80"
	if u.Scheme == "https" {
		defaultPort = "443"
	}
	h, p, ok := parseHostAndPort(u.Host, defaultPort)
	if !ok || p != bindPort {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	_, match := allowed[h]
	return match
}

func hasJSONContentType(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func browserSecurityMiddleware(next http.Handler, bindHost, bindPort string) http.Handler {
	allowed := allowedHostSet(bindHost)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowedHostHeader(r.Host, allowed, bindPort) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !isAllowedOriginHeader(r.Header.Get("Origin"), allowed, bindPort) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
