package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runCLI(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runCLI(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printUsage()
		return nil
	}

	verbose := false
	filteredArgs := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--verbose" || arg == "-v" {
			verbose = true
		} else {
			filteredArgs = append(filteredArgs, arg)
		}
	}
	if len(filteredArgs) == 0 {
		printUsage()
		return nil
	}
	args = filteredArgs

	switch args[0] {
	case "help", "--help", "-h":
		printUsage()
		return nil
	case "index":
		if len(args) < 2 {
			return fmt.Errorf("usage: codepilot index [--verbose] <repository>")
		}
		return runIndex(ctx, args[1], verbose)
	case "ask":
		opts, rest, err := parseLLMCLIFlags("ask", args[1:], false)
		if err != nil {
			return err
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: codepilot ask [-no-think] [-llm-timeout 120s] <repository> <question>")
		}
		return runAsk(ctx, rest[0], strings.Join(rest[1:], " "), verbose, opts)
	case "agent":
		opts, rest, err := parseLLMCLIFlags("agent", args[1:], true)
		if err != nil {
			return err
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: codepilot agent [-no-think] [-llm-timeout 120s] [-agent-timeout 2m] <repository> <goal>")
		}
		return runAgent(ctx, rest[0], strings.Join(rest[1:], " "), verbose, opts)
	case "tool":
		if len(args) < 3 {
			return fmt.Errorf("usage: codepilot tool <repository> <tool_name> [args_json]")
		}
		argsJSON := "{}"
		if len(args) >= 4 {
			argsJSON = strings.Join(args[3:], " ")
		}
		return runTool(ctx, args[1], args[2], argsJSON, verbose)
	case "eval":
		if len(args) < 2 {
			return fmt.Errorf("usage: codepilot eval <repository>")
		}
		return runEval(ctx, args[1], verbose)
	case "mcp":
		if len(args) < 2 {
			return fmt.Errorf("usage: codepilot mcp <repository>")
		}
		return runMCP(ctx, args[1], verbose)
	case "ui", "console":
		if len(args) < 2 {
			return fmt.Errorf("usage: codepilot ui [--port 8080] <repository>")
		}
		port := "8080"
		repo := args[1]
		if len(args) >= 4 && (args[1] == "--port" || args[1] == "-p") {
			port = args[2]
			repo = args[3]
		}
		return runUI(ctx, repo, port, verbose)
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage() {
	fmt.Print(`CodePilot - AI-Powered Repository-Aware Software Engineering Assistant

Usage:
  codepilot index [--verbose] <repository>     Incrementally index a repository
  codepilot ask [-no-think] [-llm-timeout 120s] <repository> <question>
                                               Ask a source-grounded question
  codepilot agent [-no-think] [-llm-timeout 120s] [-agent-timeout 2m] <repository> <goal>
                                               Run autonomous multi-step reasoning agent
  codepilot tool <repository> <name> [args]    Directly run a deterministic intelligence tool
  codepilot eval <repository>                  Run retrieval evaluation & regression gate
  codepilot mcp <repository>                   Start stdio Model Context Protocol (MCP) server
  codepilot ui [--port 8080] <repository>      Start web observability console & API
  codepilot help                               Show this help message
`)
}

func newCLIIndexer(store indexer.IndexStore, config indexer.IndexConfig, verbose bool) *indexer.IncrementalIndexer {
	var logger telemetry.StructuredLogger
	if verbose {
		logger = telemetry.NewJSONLogger(os.Stderr)
	}
	return &indexer.IncrementalIndexer{
		Config:   config,
		Embedder: agent.NewEmbeddingClient("http://localhost:11434", config.EmbeddingModel),
		Hasher:   &indexer.SHA256FileHasher{},
		Store:    store,
		Scanner:  &indexer.RepositoryScanner{Options: config.ScannerOptions()},
		Logger:   logger,
	}
}

func runIndex(ctx context.Context, root string, verbose bool) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	idx := newCLIIndexer(store, indexer.DefaultIndexConfig(), verbose)
	indexed, err := idx.Index(ctx, root)
	if err != nil {
		return err
	}

	fmt.Printf("Indexed %s successfully.\n", indexed.Root)
	fmt.Println(indexed.Metrics.String())
	return nil
}

type llmCLIOptions struct {
	noThink      bool
	llmTimeout   time.Duration
	agentTimeout time.Duration
}

func parseLLMCLIFlags(name string, args []string, includeAgentTimeout bool) (llmCLIOptions, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	var opts llmCLIOptions
	fs.BoolVar(&opts.noThink, "no-think", false, "explicitly send think:false to Ollama")
	fs.DurationVar(&opts.llmTimeout, "llm-timeout", 120*time.Second, "per-request HTTP timeout for LLM calls")
	if includeAgentTimeout {
		fs.DurationVar(&opts.agentTimeout, "agent-timeout", 2*time.Minute, "overall timeout for an agent run")
	}
	if err := fs.Parse(args); err != nil {
		return llmCLIOptions{}, nil, err
	}
	if opts.llmTimeout <= 0 {
		return llmCLIOptions{}, nil, fmt.Errorf("-llm-timeout must be positive: %v", opts.llmTimeout)
	}
	if includeAgentTimeout && opts.agentTimeout <= 0 {
		return llmCLIOptions{}, nil, fmt.Errorf("-agent-timeout must be positive: %v", opts.agentTimeout)
	}
	return opts, fs.Args(), nil
}

func configureCLILLMClient(opts llmCLIOptions) *agent.LLMClient {
	llm := &agent.LLMClient{
		BaseURL:    "http://localhost:11434",
		Model:      "qwen3:8b",
		HTTPClient: &http.Client{Timeout: opts.llmTimeout},
	}
	if opts.noThink {
		think := false
		llm.Think = &think
	}
	return llm
}

func runAsk(ctx context.Context, root, question string, verbose bool, opts llmCLIOptions) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return err
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}
	embedder, ok := idx.Embedder.(*agent.EmbeddingClient)
	if !ok {
		return fmt.Errorf("embedding client is required to count tokens")
	}
	llm := configureCLILLMClient(opts)
	assistant, err := agent.NewCodeAssistant(repo, llm, embedder, 2048)
	if err != nil {
		return err
	}
	answer, err := assistant.AskContext(ctx, question)
	if err != nil {
		return err
	}
	fmt.Println(answer)
	return nil
}

func runAgent(ctx context.Context, root, goal string, verbose bool, opts llmCLIOptions) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return err
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}

	tools := agent.NewCodePilotTools(repo)
	llm := configureCLILLMClient(opts)
	agentInstance := agent.NewCodePilotAgent(tools, llm)
	agentInstance.MaxRunDuration = opts.agentTimeout

	fmt.Printf("Starting CodePilot Agent for goal: %q\n\n", goal)
	res, err := agentInstance.Run(ctx, goal)
	if res != nil {
		for _, step := range res.Steps {
			fmt.Printf("[Step %d]\n", step.StepNumber)
			if step.Thought != "" {
				fmt.Printf("Thought: %s\n", step.Thought)
			}
			if step.ToolName != "" {
				fmt.Printf("Action: %s(%s)\n", step.ToolName, step.ToolArgs)
			}
			if step.Observation != "" {
				fmt.Printf("Observation:\n%s\n\n", step.Observation)
			}
		}
	}
	if err != nil {
		return err
	}

	fmt.Printf("Final Answer:\n%s\n\n(Duration: %v, Completed: %t)\n", res.Answer, res.Duration.Round(time.Millisecond), res.Completed)
	return nil
}

func runTool(ctx context.Context, root, toolName, argsJSON string, verbose bool) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return err
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}

	var args map[string]any
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return fmt.Errorf("parse tool arguments JSON: %w", err)
		}
	}

	tools := agent.NewCodePilotTools(repo)
	result, err := tools.ExecuteTool(toolName, args)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func runEval(ctx context.Context, root string, verbose bool) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return err
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}

	retriever := repo.Retriever()
	dataset := telemetry.StandardBenchmarkDataset()
	fmt.Printf("Running retrieval benchmark evaluation on %s (%d queries)...\n", root, len(dataset))

	adapter := &retrievalEvaluatorAdapter{retriever: retriever}
	report, err := telemetry.EvaluateRetriever(adapter, dataset)
	if err != nil {
		return err
	}

	fmt.Println(report.String())

	gate := telemetry.DefaultRegressionGate()
	if err := gate.Validate(report); err != nil {
		return fmt.Errorf("REGRESSION GATE FAILED:\n%w", err)
	}

	fmt.Println("SUCCESS: All regression gates passed.")
	return nil
}

type retrievalEvaluatorAdapter struct {
	retriever *retrieval.HybridEvidenceRetriever
}

func (a *retrievalEvaluatorAdapter) Retrieve(query string) ([]telemetry.EvidenceCandidate, error) {
	cands, err := a.retriever.Retrieve(query)
	if err != nil {
		return nil, err
	}
	out := make([]telemetry.EvidenceCandidate, len(cands))
	for i, c := range cands {
		out[i] = telemetry.EvidenceCandidate{
			Chunk: telemetry.CandidateChunk{
				Name:       c.Chunk.Name,
				SourceFile: c.Chunk.SourceFile,
				StartLine:  c.Chunk.StartLine,
				EndLine:    c.Chunk.EndLine,
				Kind:       string(c.Chunk.Kind),
			},
			Score: c.Score,
		}
	}
	return out, nil
}

func runMCP(ctx context.Context, root string, verbose bool) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return err
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}

	tools := agent.NewCodePilotTools(repo)
	server := agent.NewMCPServer(tools)

	fmt.Fprintf(os.Stderr, "CodePilot MCP server listening on stdio for %q...\n", root)
	return server.Serve(ctx, os.Stdin, os.Stdout)
}

func runUI(ctx context.Context, root string, port string, verbose bool) error {
	store, err := indexer.NewFilesystemIndexStore("")
	if err != nil {
		return err
	}
	config := indexer.DefaultIndexConfig()
	idx := newCLIIndexer(store, config, verbose)
	state, err := idx.Load(ctx, root)
	if err != nil {
		return fmt.Errorf("load index: %w (did you run 'codepilot index %s' first?)", err, root)
	}
	repo, err := retrieval.NewIndexedRepository(state, idx.Embedder)
	if err != nil {
		return err
	}

	tools := agent.NewCodePilotTools(repo)
	tools.Metrics = telemetry.NewRuntimeMetrics(0)
	if port == "" {
		port = "8080"
	}
	handler := newUIHandler(root, repo, tools, "127.0.0.1", port)
	addr := net.JoinHostPort("127.0.0.1", port)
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
		fmt.Printf("CodePilot Observability Console listening on http://%s for %s\n", addr, root)
		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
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

func buildStatsPayload(root string, repo *retrieval.IndexedRepository, metrics *telemetry.RuntimeMetrics) map[string]any {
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
		"repositoryId":   sanitizeRepositoryID(root),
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

func newUIHandler(root string, repo *retrieval.IndexedRepository, tools *agent.CodePilotTools, bindHost, bindPort string) http.Handler {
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

	// API: Workspace file & symbol tree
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

	// API: Stats
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(buildStatsPayload(root, repo, metrics)); err != nil {
			fmt.Fprintf(os.Stderr, "stats encode error: %v\n", err)
		}
	})

	// API: Retrieval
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
		if k > 25 {
			k = 25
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
			SemanticScore *float64    `json:"semanticScore"`
			LexicalScore  *float64    `json:"lexicalScore"`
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
				SemanticScore: nil,
				LexicalScore:  nil,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"results": items}); err != nil {
			fmt.Fprintf(os.Stderr, "retrieve encode error: %v\n", err)
		}
	})

	// Serve web/dist directory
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
			fmt.Fprint(w, `<!DOCTYPE html><html><body style="font-family:sans-serif;padding:2rem;background:#0f172a;color:#fff"><h2>CodePilot API Server Running</h2><p>Frontend assets can be served by running <code>cd web && npm run dev</code> or <code>npm run build</code></p></body></html>`)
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
