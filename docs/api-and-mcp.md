# HTTP API & MCP Reference

All endpoints, flags, limits, and schemas below are verified directly against `cmd/codepilot-server/main.go`, `cmd/codepilot/main.go`, `internal/agent/tools.go`, and `internal/agent/mcp.go`.

---

## HTTP API

Both `codepilot-server` and `codepilot ui` bind to `127.0.0.1:8080` by default and wrap routes with:
1. **`browserSecurityMiddleware`** — validates `Host` and (when present) `Origin` against the listener's allowed host set and port; rejects disallowed values with `403 Forbidden` and emits no permissive CORS headers.
2. **`httpMetricsMiddleware`** — records HTTP duration and status code (`2xx`/`3xx` = success, `4xx`/`5xx` = error) for all routes **except** `/api/stats` (no self-observation). `/api/retrieve` is additionally recorded in the `retrieval` series.

Server timeouts (`cmd/codepilot-server/main.go` and `cmd/codepilot/main.go`):
- `ReadHeaderTimeout`: `5s`
- `ReadTimeout`: `30s`
- `WriteTimeout`: `130s`
- `IdleTimeout`: `60s`
- `MaxHeaderBytes`: `1 MiB` (`1 << 20`)
- Graceful shutdown timeout: `10s`

### Endpoints

> There is **no `/health` endpoint** in the current server.

| Method | Path | Server | Description |
| :--- | :--- | :--- | :--- |
| `GET` | `/api/workspace` | Both | Returns indexed files grouped by path with their AST chunks |
| `GET` | `/api/stats` | Both | Returns live runtime telemetry and real index metadata (excluded from self-observation) |
| `GET` | `/api/retrieve?q=...&k=...` | Both | Runs hybrid retrieval (`k` default `5`, capped at `25`; non-positive/invalid `k` falls back to `5`) |
| `POST` | `/api/agent` | `codepilot-server` only | Runs the ReAct agent (uses `http://localhost:11434`, model `qwen3:8b`, `120s` HTTP timeout) |
| `POST` | `/api/tool` | `codepilot-server` only | Executes a single registered tool via `CodePilotTools.ExecuteTool` |
| `GET` | `/` | Both | Serves `web/dist/` static assets if present, or a minimal HTML fallback |

### Request Validation Rules (`POST /api/agent` & `POST /api/tool`)
- Requires `Content-Type: application/json` (`415 Unsupported Media Type` otherwise).
- Maximum body size: `1 MiB` (`maxHTTPRequestBodyBytes = 1 << 20`).
- Strict decoding (`decodeStrictJSON`): `DisallowUnknownFields()` and requires `io.EOF` after the first JSON value (rejects trailing objects/scalars with `400 Bad Request`).
- `/api/tool` maps `agent.ErrInvalidToolInput` to `400 Bad Request` (`"invalid tool request"`) and other errors to `500 Internal Server Error` (`"tool execution failed"`), keeping internal details out of response bodies.

### Examples

```bash
# List workspace files and chunks
curl http://127.0.0.1:8080/api/workspace

# Live stats
curl http://127.0.0.1:8080/api/stats

# Hybrid retrieval (top 5)
# Returns combinedScore (fused RRF score), semanticScore: null, lexicalScore: null
curl "http://127.0.0.1:8080/api/retrieve?q=HandleRequest&k=5"

# Execute a deterministic tool
curl -X POST http://127.0.0.1:8080/api/tool \
  -H "Content-Type: application/json" \
  -d '{"name":"find_symbol","args":{"name":"ProcessOrder"}}'

# Run the ReAct agent (requires local Ollama with qwen3:8b)
curl -X POST http://127.0.0.1:8080/api/agent \
  -H "Content-Type: application/json" \
  -d '{"goal":"Explain how ProcessOrder charges a card"}'
```

### `/api/stats` Schema & Percentile Thresholds

```json
{
  "repositoryId": "my-repo",
  "filesScanned": 30,
  "chunksEmbedded": 317,
  "filesUnchanged": 0,
  "filesIndexed": 30,
  "chunksTotal": 317,
  "indexingTimeMs": 98.4,
  "indexSizeBytes": null,
  "sampleCount": 0,
  "p50LatencyMs": null,
  "p95LatencyMs": null,
  "p99LatencyMs": null,
  "requests":  { "total": 0, "success": 0, "errors": 0, "sampleCount": 0, "p50LatencyMs": null, "p95LatencyMs": null, "p99LatencyMs": null },
  "retrieval": { "total": 0, "success": 0, "errors": 0, "sampleCount": 0, "p50LatencyMs": null, "p95LatencyMs": null, "p99LatencyMs": null },
  "agent":     { "total": 0, "success": 0, "errors": 0, "sampleCount": 0, "p50LatencyMs": null, "p95LatencyMs": null, "p99LatencyMs": null },
  "tools":     { "total": 0, "success": 0, "errors": 0, "sampleCount": 0, "p50LatencyMs": null, "p95LatencyMs": null, "p99LatencyMs": null }
}
```

- `repositoryId` is sanitized via `sanitizeRepositoryID` (basename only, or `"repository"` — never an absolute host path).
- When started from a persisted index (`Load()`), `filesScanned`, `chunksEmbedded`, `filesUnchanged`, and `indexingTimeMs` are `null` because `Load()` does not scan or embed. `filesIndexed` and `chunksTotal` reflect the loaded index.
- `indexSizeBytes` is currently `null` (not measured at runtime).
- Latency ring buffer keeps at most **`1024` samples** per category (in-memory only; resets on restart).
- Nearest-rank percentile availability thresholds (availability only, not statistical stability):
  - `p50LatencyMs`: `sampleCount >= 1` (`null` otherwise)
  - `p95LatencyMs`: `sampleCount >= 20` (`null` otherwise)
  - `p99LatencyMs`: `sampleCount >= 100` (`null` otherwise)

---

## Model Context Protocol (MCP) Server

Start over stdio using either binary:
```bash
./bin/codepilot-server -mcp /path/to/repository
# or
./bin/codepilot mcp /path/to/repository
```

### Transport & Protocol Details (`internal/agent/mcp.go`)
- Transport: newline-delimited JSON-RPC 2.0 over `stdin`/`stdout` (diagnostics go to `stderr` only).
- Protocol version advertised in `initialize`: `"2024-11-05"`.
- Framing limits:
  - `maxMCPMessageBytes`: `1 MiB` (`1 * 1024 * 1024`)
  - `maxMCPDiscardBytes`: `1 MiB` (`1 * 1024 * 1024`) — terminates transport if an oversized input line does not end within this bound
  - `maxMCPOutputBytes`: `256 KiB` (`256 * 1024`) — tool output truncated with `\n...[truncated]`
- Error handling:
  - Malformed JSON returns `-32700 Parse error`.
  - Structurally invalid JSON-RPC (including non-object `initialize.params`) returns `-32600 Invalid Request`.
  - Integer request IDs are preserved losslessly (no `float64` conversion).
  - `tools/list` returns `inputSchema.required` sorted deterministically.
  - Repository-root errors are sanitized so absolute host paths are not leaked.

### Registered Tools (`internal/agent/tools.go`)

Unknown arguments are rejected on every tool. All tool calls flow through `CodePilotTools.ExecuteTool`.

| Tool | Parameters | Constraints / Defaults |
| :--- | :--- | :--- |
| `search_code` | `query` (string, required), `limit` (integer) | `limit`: default `5`, min `1`, max `25` |
| `read_file` | `path` (string, required), `start_line` (integer), `end_line` (integer) | `start_line`: default `1`, min `1`; `end_line`: default `0` (EOF). Enforces manifest allowlist, sensitive-path filter, `os.OpenRoot`, regular-file check, max `512 KiB` file / `500` lines / `64 KiB` output / `1 MiB` line |
| `list_files` | `prefix` (string) | Optional directory prefix filter over manifest files |
| `find_symbol` | `name` (string, required) | Capped at `100` results (`maxSymbolResults`) |
| `find_callers` | `function_name` (string, required) | Capped at `100` results (`maxSymbolResults`), deduplicated |
| `find_callees` | `function_name` (string, required) | Capped at `100` results (`maxSymbolResults`), deduplicated |
| `get_file_outline` | `path` (string, required) | Returns structs, functions, and methods in the file |

### Example MCP Session

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"example-client","version":"1.0.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"find_callers","arguments":{"function_name":"ChargeCard"}}}
```

### Validation Status
- MCP was validated in Gate 3.5 (`TestIntegrationG35_MCPSubprocessStdio`) using a **real compiled `codepilot-server -mcp` subprocess and protocol-level stdio client** over OS pipes (covering `initialize`, `notifications/initialized`, `tools/list` schema validation, `tools/call` across `list_files`/`find_symbol`/`read_file`/`find_callers`/`find_callees`, unknown tool and traversal error sanitization, clean EOF exit, and abrupt stdout disconnect).
- It has **not** been externally validated with `@modelcontextprotocol/inspector`.
