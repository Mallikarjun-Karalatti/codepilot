package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
	"codepilot/internal/telemetry"
)

type g35Embedder struct {
	dim int
}

func (e g35Embedder) Embed(string) ([]float64, error) {
	dim := e.dim
	if dim <= 0 {
		dim = 3
	}
	v := make([]float64, dim)
	v[0] = 1.0
	return v, nil
}

func setupG35Repo(t *testing.T, dim int, storeDir string) (rootDir string, repo *retrieval.IndexedRepository, tools *agent.CodePilotTools) {
	t.Helper()
	rootDir = t.TempDir()
	ordersDir := filepath.Join(rootDir, "orders")
	if err := os.MkdirAll(ordersDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	gatewaySrc := `package orders

type PaymentGateway struct{}

func (g *PaymentGateway) ChargeCard(amount int) bool {
	return amount > 0
}
`
	checkoutSrc := `package orders

type CheckoutService struct {
	Gateway *PaymentGateway
}

func (c *CheckoutService) ProcessOrder(total int) bool {
	return c.Gateway.ChargeCard(total)
}
`
	if err := os.WriteFile(filepath.Join(ordersDir, "gateway.go"), []byte(gatewaySrc), 0o600); err != nil {
		t.Fatalf("WriteFile(gateway.go) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(ordersDir, "checkout.go"), []byte(checkoutSrc), 0o600); err != nil {
		t.Fatalf("WriteFile(checkout.go) error = %v", err)
	}

	store, err := indexer.NewFilesystemIndexStore(storeDir)
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	cfg := indexer.DefaultIndexConfig()
	cfg.EmbeddingDimension = dim
	emb := g35Embedder{dim: dim}
	idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: emb, Store: store}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	repo, err = retrieval.NewIndexedRepository(state, emb)
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	tools = agent.NewCodePilotTools(repo)
	return rootDir, repo, tools
}

func startG35TCPServer(t *testing.T, handlerFactory func(port string) http.Handler) (baseURL string, server *http.Server, done <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	port := strconv.Itoa(tcpAddr.Port)
	baseURL = "http://" + net.JoinHostPort("127.0.0.1", port)

	server = &http.Server{
		Handler:           handlerFactory(port),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(ln)
	}()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			_ = server.Close()
		}
		select {
		case <-errCh:
		case <-time.After(3 * time.Second):
		}
	})
	return baseURL, server, errCh
}

func TestIntegrationG35_HTTPEndToEndAndValidation(t *testing.T) {
	rootDir, repo, tools := setupG35Repo(t, 3, t.TempDir())
	baseURL, _, _ := startG35TCPServer(t, func(port string) http.Handler {
		return newServerHandler(rootDir, repo, tools, "127.0.0.1", port)
	})
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	doReq := func(ctx context.Context, method, path string, body io.Reader, headers map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
		if err != nil {
			t.Fatalf("NewRequest(%s %s) error = %v", method, path, err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do(%s %s) error = %v", method, path, err)
		}
		return resp
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Workspace + Stats sanity.
	resp := doReq(ctx, http.MethodGet, "/api/workspace", nil, nil)
	wsRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(wsRaw), "orders/checkout.go") {
		t.Fatalf("GET /api/workspace = (%d, %s), want 200 containing orders/checkout.go", resp.StatusCode, string(wsRaw))
	}

	// 2. Retrieve normal, negative k, oversized k.
	for _, path := range []string{"/api/retrieve?q=ProcessOrder&k=3", "/api/retrieve?q=ProcessOrder&k=-1", "/api/retrieve?q=ProcessOrder&k=999"} {
		r := doReq(ctx, http.MethodGet, path, nil, nil)
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%s)", path, r.StatusCode, string(body))
		}
		var parsed struct {
			Results []json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("GET %s decode error = %v", path, err)
		}
		if len(parsed.Results) > maxRetrieveLimit {
			t.Fatalf("GET %s returned %d results > cap %d", path, len(parsed.Results), maxRetrieveLimit)
		}
	}

	// 3. Tool valid, unknown, traversal, malformed JSON, oversized body (>1 MiB).
	jsonHdr := map[string]string{"Content-Type": "application/json"}
	r := doReq(ctx, http.MethodPost, "/api/tool", strings.NewReader(`{"name":"find_symbol","args":{"name":"ProcessOrder"}}`), jsonHdr)
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "ProcessOrder") {
		t.Fatalf("POST /api/tool valid = (%d, %s)", r.StatusCode, string(body))
	}

	for _, tc := range []struct {
		name     string
		endpoint string
		body     string
		wantCode int
	}{
		{"tool unknown", "/api/tool", `{"name":"unknown","args":{}}`, http.StatusBadRequest},
		{"tool traversal", "/api/tool", `{"name":"read_file","args":{"path":"../secret.go"}}`, http.StatusBadRequest},
		{"tool malformed json", "/api/tool", `{bad`, http.StatusBadRequest},
		{"tool oversized body", "/api/tool", `{"name":"find_symbol","args":{"name":"` + strings.Repeat("a", maxHTTPRequestBodyBytes+64) + `"}}`, http.StatusBadRequest},
		{"agent malformed json", "/api/agent", `{bad`, http.StatusBadRequest},
		{"agent oversized body", "/api/agent", `{"goal":"` + strings.Repeat("a", maxHTTPRequestBodyBytes+64) + `"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doReq(ctx, http.MethodPost, tc.endpoint, strings.NewReader(tc.body), jsonHdr)
			errBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("%s status = %d, want %d (body=%s)", tc.name, resp.StatusCode, tc.wantCode, string(errBody))
			}
			if strings.Contains(string(errBody), rootDir) {
				t.Fatalf("%s leaked repository path in error body: %s", tc.name, string(errBody))
			}
		})
	}

	// 4. Method not allowed (405) and forbidden Origin (403).
	for _, tc := range []struct {
		method   string
		path     string
		headers  map[string]string
		wantCode int
	}{
		{http.MethodDelete, "/api/workspace", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/tool", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/stats", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
	} {
		resp := doReq(ctx, tc.method, tc.path, nil, tc.headers)
		resp.Body.Close()
		if resp.StatusCode != tc.wantCode {
			t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.wantCode)
		}
	}

	// 5. Client-side request cancellation (distinct from server failure).
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	cReq, _ := http.NewRequestWithContext(canceledCtx, http.MethodGet, baseURL+"/api/workspace", nil)
	if _, err := client.Do(cReq); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled client request, got %v", err)
	}
}

func TestIntegrationG35_HTTPConcurrencyAndGracefulShutdown(t *testing.T) {
	rootDir, repo, tools := setupG35Repo(t, 3, t.TempDir())
	gateStarted := make(chan struct{})
	gateRelease := make(chan struct{})
	var gateOnce sync.Once

	baseURL, server, errCh := startG35TCPServer(t, func(port string) http.Handler {
		inner := newServerHandler(rootDir, repo, tools, "127.0.0.1", port)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/workspace" && r.URL.Query().Get("hold") == "1" {
				gateOnce.Do(func() { close(gateStarted) })
				<-gateRelease
			}
			inner.ServeHTTP(w, r)
		})
	})

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 32},
	}
	defer client.CloseIdleConnections()

	const workers = 6
	const iters = 5
	var wg sync.WaitGroup
	wg.Add(workers)
	errCollector := make(chan error, workers*iters*5)

	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				// 1. /api/workspace (200 -> counted)
				resp, err := client.Get(baseURL + "/api/workspace")
				if err != nil || resp.StatusCode != http.StatusOK {
					errCollector <- fmt.Errorf("workspace: err=%v resp=%v", err, resp)
					if resp != nil {
						resp.Body.Close()
					}
					continue
				}
				resp.Body.Close()

				// 2. /api/retrieve (200 -> counted in requests + retrieval)
				resp, err = client.Get(baseURL + "/api/retrieve?q=ProcessOrder&k=3")
				if err != nil || resp.StatusCode != http.StatusOK {
					errCollector <- fmt.Errorf("retrieve: err=%v resp=%v", err, resp)
					if resp != nil {
						resp.Body.Close()
					}
					continue
				}
				resp.Body.Close()

				// 3. /api/tool (200 -> counted in requests + tools)
				resp, err = client.Post(baseURL+"/api/tool", "application/json", strings.NewReader(`{"name":"find_symbol","args":{"name":"ChargeCard"}}`))
				if err != nil || resp.StatusCode != http.StatusOK {
					errCollector <- fmt.Errorf("tool: err=%v resp=%v", err, resp)
					if resp != nil {
						resp.Body.Close()
					}
					continue
				}
				resp.Body.Close()
			}
			// 4. /api/stats (200 -> excluded from request/retrieval counters)
			resp, err := client.Get(baseURL + "/api/stats")
			if err != nil || resp.StatusCode != http.StatusOK {
				errCollector <- fmt.Errorf("stats: err=%v resp=%v", err, resp)
			}
			if resp != nil {
				resp.Body.Close()
			}
			// 5. Forbidden Origin (403 -> rejected outside httpMetricsMiddleware, excluded)
			req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/workspace", nil)
			req.Header.Set("Origin", "https://evil.example")
			resp, err = client.Do(req)
			if err != nil || resp.StatusCode != http.StatusForbidden {
				errCollector <- fmt.Errorf("forbidden origin: err=%v resp=%v", err, resp)
			}
			if resp != nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	close(errCollector)
	for err := range errCollector {
		t.Fatalf("concurrent HTTP request failed: %v", err)
	}

	// Verify exact metric accounting.
	statsResp, err := client.Get(baseURL + "/api/stats")
	if err != nil {
		t.Fatalf("GET /api/stats error = %v", err)
	}
	var stats struct {
		Requests  telemetry.OperationMetrics `json:"requests"`
		Retrieval telemetry.OperationMetrics `json:"retrieval"`
		Tools     telemetry.OperationMetrics `json:"tools"`
	}
	if err := json.NewDecoder(statsResp.Body).Decode(&stats); err != nil {
		statsResp.Body.Close()
		t.Fatalf("decode stats: %v", err)
	}
	statsResp.Body.Close()

	wantCounted := int64(workers * iters * 3)
	wantRetrieval := int64(workers * iters)
	wantTools := int64(workers * iters)
	if stats.Requests.Total != wantCounted || stats.Requests.Success != wantCounted || stats.Requests.Errors != 0 {
		t.Fatalf("requests = %+v, want %d/%d/0 (stats and 403 excluded)", stats.Requests, wantCounted, wantCounted)
	}
	if stats.Retrieval.Total != wantRetrieval || stats.Tools.Total != wantTools {
		t.Fatalf("retrieval=%+v tools=%+v, want %d each", stats.Retrieval, stats.Tools, wantTools)
	}

	// Graceful shutdown: hold an active request, initiate Shutdown, verify it completes cleanly,
	// and verify new requests are rejected after shutdown.
	inFlightDone := make(chan error, 1)
	go func() {
		r, err := client.Get(baseURL + "/api/workspace?hold=1")
		if err != nil {
			inFlightDone <- err
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			inFlightDone <- fmt.Errorf("in-flight status = %d, want 200", r.StatusCode)
			return
		}
		inFlightDone <- nil
	}()
	select {
	case <-gateStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request never reached server handler")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownDone <- server.Shutdown(ctx)
	}()

	// Release held request so Shutdown drains it cleanly.
	close(gateRelease)
	if err := <-inFlightDone; err != nil {
		t.Fatalf("active request did not complete during shutdown: %v", err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("server.Shutdown() error = %v", err)
	}
	select {
	case serveErr := <-errCh:
		if !errors.Is(serveErr, http.ErrServerClosed) {
			t.Fatalf("server.Serve() = %v, want http.ErrServerClosed", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Serve() did not exit after Shutdown")
	}

	if _, err := client.Get(baseURL + "/api/stats"); err == nil {
		t.Fatal("expected new request after shutdown to be rejected")
	}
}

func isolatedCacheEnv(t *testing.T) (env []string, storeDir string) {
	t.Helper()
	fakeHome := t.TempDir()
	fakeCache := t.TempDir()
	if runtime.GOOS == "darwin" {
		storeDir = filepath.Join(fakeHome, "Library", "Caches", "codepilot")
	} else {
		storeDir = filepath.Join(fakeCache, "codepilot")
	}
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(storeDir) error = %v", err)
	}
	env = append(os.Environ(),
		"HOME="+fakeHome,
		"XDG_CACHE_HOME="+fakeCache,
	)
	return env, storeDir
}

func buildServerBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "codepilot-server")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build codepilot-server error = %v\n%s", err, string(out))
	}
	return binPath
}

type mcpSubprocessClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *bytes.Buffer
	reaped bool
}

func startMCPSubprocess(t *testing.T, binPath, repoDir string, env []string) *mcpSubprocessClient {
	t.Helper()
	cmd := exec.Command(binPath, "-mcp", repoDir)
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start() error = %v", err)
	}
	c := &mcpSubprocessClient{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdoutPipe),
		stderr: &stderr,
	}
	t.Cleanup(func() {
		if c.reaped {
			return
		}
		_ = c.stdin.Close()
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	})
	return c
}

func (c *mcpSubprocessClient) sendLine(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(c.stdin, line+"\n"); err != nil {
		t.Fatalf("write MCP request failed: %v (stderr=%s)", err, c.stderr.String())
	}
}

func (c *mcpSubprocessClient) readEnvelope(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, err := c.stdout.ReadString('\n')
		ch <- readResult{line: line, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read MCP response failed: %v (stderr=%s)", res.err, c.stderr.String())
		}
		trimmed := strings.TrimSpace(res.line)
		var env map[string]any
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			t.Fatalf("MCP stdout emitted non-JSON line %q: %v (stderr=%s)", trimmed, err, c.stderr.String())
		}
		if env["jsonrpc"] != "2.0" {
			t.Fatalf("invalid jsonrpc version in envelope: %+v", env)
		}
		return env
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for MCP response (stderr=%s)", c.stderr.String())
		return nil
	}
}

func (c *mcpSubprocessClient) waitWithTimeout(t *testing.T, timeout time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- c.cmd.Wait()
	}()
	select {
	case err := <-done:
		c.reaped = true
		return err
	case <-time.After(timeout):
		_ = c.cmd.Process.Kill()
		<-done
		c.reaped = true
		t.Fatalf("MCP subprocess did not exit within %v (stderr=%s)", timeout, c.stderr.String())
		return nil
	}
}

func TestIntegrationG35_MCPSubprocessStdio(t *testing.T) {
	binPath := buildServerBinary(t)
	env, storeDir := isolatedCacheEnv(t)
	// Match DefaultIndexConfig().EmbeddingDimension (4096) so the server loads cleanly.
	rootDir, _, _ := setupG35Repo(t, indexer.DefaultIndexConfig().EmbeddingDimension, storeDir)

	// 1. Full MCP session + clean EOF exit.
	t.Run("full_session_and_clean_eof", func(t *testing.T) {
		c := startMCPSubprocess(t, binPath, rootDir, env)

		c.sendLine(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"g35-client","version":"1.0.0"}}}`)
		initEnv := c.readEnvelope(t, 5*time.Second)
		if initEnv["error"] != nil || initEnv["id"] != float64(1) {
			t.Fatalf("unexpected initialize response: %+v", initEnv)
		}

		// Notification must produce no response.
		c.sendLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

		// Discover tools and structurally validate schemas.
		c.sendLine(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		listEnv := c.readEnvelope(t, 5*time.Second)
		if listEnv["error"] != nil || listEnv["id"] != float64(2) {
			t.Fatalf("unexpected tools/list response: %+v", listEnv)
		}
		resMap, ok := listEnv["result"].(map[string]any)
		if !ok {
			t.Fatalf("tools/list result not object: %+v", listEnv)
		}
		toolsSlice, ok := resMap["tools"].([]any)
		if !ok || len(toolsSlice) == 0 {
			t.Fatalf("tools/list returned empty tools: %+v", resMap)
		}
		for _, item := range toolsSlice {
			toolObj, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("tool entry not object: %+v", item)
			}
			if name, _ := toolObj["name"].(string); name == "" {
				t.Fatalf("tool missing name: %+v", toolObj)
			}
			if desc, _ := toolObj["description"].(string); desc == "" {
				t.Fatalf("tool missing description: %+v", toolObj)
			}
			schema, ok := toolObj["inputSchema"].(map[string]any)
			if !ok || schema["type"] != "object" {
				t.Fatalf("tool inputSchema invalid: %+v", toolObj)
			}
			if reqRaw, hasReq := schema["required"]; hasReq {
				reqArr, ok := reqRaw.([]any)
				if !ok {
					t.Fatalf("inputSchema.required not array: %+v", toolObj)
				}
				names := make([]string, len(reqArr))
				for i, r := range reqArr {
					names[i], _ = r.(string)
				}
				if !sort.StringsAreSorted(names) {
					t.Fatalf("inputSchema.required not deterministically sorted: %v", names)
				}
			}
		}

		// Tool calls: list_files, find_symbol, read_file, find_callers, find_callees.
		toolCalls := []struct {
			id      int
			payload string
			wantSub string
		}{
			{3, `{"name":"list_files","arguments":{}}`, "orders/checkout.go"},
			{4, `{"name":"find_symbol","arguments":{"name":"ProcessOrder"}}`, "ProcessOrder"},
			{5, `{"name":"read_file","arguments":{"path":"orders/checkout.go","start_line":1,"end_line":10}}`, "CheckoutService"},
			{6, `{"name":"find_callers","arguments":{"function_name":"ChargeCard"}}`, "ProcessOrder"},
			{7, `{"name":"find_callees","arguments":{"function_name":"ProcessOrder"}}`, "ChargeCard"},
		}
		for _, tc := range toolCalls {
			c.sendLine(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, tc.id, tc.payload))
			env := c.readEnvelope(t, 5*time.Second)
			if env["error"] != nil || env["id"] != float64(tc.id) {
				t.Fatalf("tools/call id=%d error: %+v", tc.id, env)
			}
			raw, _ := json.Marshal(env["result"])
			if !strings.Contains(string(raw), tc.wantSub) {
				t.Fatalf("tools/call id=%d missing %q in %s", tc.id, tc.wantSub, string(raw))
			}
		}

		// Unknown tool and traversal error must not leak absolute host paths.
		c.sendLine(t, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"does_not_exist","arguments":{}}}`)
		unknownEnv := c.readEnvelope(t, 5*time.Second)
		unknownRaw, _ := json.Marshal(unknownEnv)
		if !strings.Contains(string(unknownRaw), "isError") && unknownEnv["error"] == nil {
			t.Fatalf("expected error response for unknown tool: %+v", unknownEnv)
		}

		c.sendLine(t, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"../outside.go"}}}`)
		travEnv := c.readEnvelope(t, 5*time.Second)
		travRaw, _ := json.Marshal(travEnv)
		if !strings.Contains(string(travRaw), "isError") && travEnv["error"] == nil {
			t.Fatalf("expected error response for traversal path: %+v", travEnv)
		}
		if strings.Contains(string(travRaw), rootDir) || strings.Contains(string(travRaw), storeDir) {
			t.Fatalf("traversal error leaked host path: %s", string(travRaw))
		}

		// Clean EOF shutdown must exit 0.
		if err := c.stdin.Close(); err != nil {
			t.Fatalf("stdin.Close() error = %v", err)
		}
		if err := c.waitWithTimeout(t, 5*time.Second); err != nil {
			t.Fatalf("MCP subprocess did not exit cleanly on EOF: %v (stderr=%s)", err, c.stderr.String())
		}
	})

	// 2. Abrupt client disconnect (closing stdout pipe early).
	t.Run("abrupt_stdout_disconnect", func(t *testing.T) {
		cmd := exec.Command(binPath, "-mcp", rootDir)
		cmd.Env = env
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe() error = %v", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe() error = %v", err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("cmd.Start() error = %v", err)
		}
		reaped := false
		t.Cleanup(func() {
			if !reaped {
				_ = stdin.Close()
				_ = stdout.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})

		if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n"); err != nil {
			t.Fatalf("write initialize error = %v", err)
		}
		reader := bufio.NewReader(stdout)
		if _, err := reader.ReadString('\n'); err != nil {
			t.Fatalf("read initialize response error = %v (stderr=%s)", err, stderr.String())
		}

		// Close stdout abruptly, then send a request and close stdin.
		_ = stdout.Close()
		_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`+"\n")
		_ = stdin.Close()

		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
			reaped = true
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			reaped = true
			t.Fatalf("MCP subprocess hung after abrupt stdout disconnect (stderr=%s)", stderr.String())
		}
	})
}
