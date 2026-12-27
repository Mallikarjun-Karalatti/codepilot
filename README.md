# CodePilot v1.0.0

> A zero-dependency (Go stdlib only) code intelligence engine, incremental Go AST indexer, hybrid retrieval pipeline, ReAct agent, Model Context Protocol (MCP) stdio server, and React/TypeScript observability console built in **pure Go** (Go 1.26.4).

[![Go Version](https://img.shields.io/badge/go-1.26.4-00ADD8?style=flat&logo=go)](go.mod)
[![Zero Dependencies](https://img.shields.io/badge/backend%20dependencies-0%20(stdlib%20only)-success)](go.mod)
[![UI: React + Vite](https://img.shields.io/badge/console-React%2019%20%2B%20TypeScript-blue)](web)

**Documentation:**
- [HTTP API & MCP Reference](docs/api-and-mcp.md)
- [Benchmarks & Methodology (G3.4 & Phase 4.2)](docs/benchmarks.md)
- [Real-World Retrieval & Agent Evaluation (Phase 4.3)](docs/evaluation.md)
- [Phase 4.4 Production-Readiness Report](docs/phase44-report.md)
- [Security Boundaries & Known Limitations](docs/security-and-limitations.md)

---

## Repository Layout

```text
codepilot/
├── .github/workflows/ci.yml  # GitHub Actions CI (Go 1.26.4 & Node 22; passing on main)
├── cmd/
│   ├── codepilot/            # CLI (index, ask, agent, tool, eval, mcp, ui)
│   └── codepilot-server/     # HTTP API, web console & MCP stdio daemon
│
├── internal/                 # Standard-library-only application packages
│   ├── indexer/              # scanner.go, models.go, code_indexer.go,
│   │                         # incremental_indexer.go, index_config.go,
│   │                         # index_store.go, manifest_diff.go, file_lock_*.go
│   ├── retrieval/            # vector_search.go, lexical_retrieval.go,
│   │                         # rrf_fusion.go, relationship_graph.go,
│   │                         # hybrid_evidence_retriever.go, indexed_repository.go
│   ├── agent/                # agent.go, tools.go, mcp.go, context_builder.go
│   └── telemetry/            # telemetry.go, metrics.go, evaluator.go
│
├── docs/                     # API/MCP, benchmark, and security documentation
├── web/                      # React 19 / TypeScript / Vite observability console
│   ├── dist/                 # Tracked production build output
│   ├── src/                  # App.tsx, types.ts, mockData.ts, components/
│   ├── package.json
│   └── package-lock.json
│
├── test/
│   ├── benchmarks/           # g34_benchmarks_test.go & legacy benchmark/scale tests
│   └── fixtures/             # sample-project/
│
├── go.mod                    # module codepilot (go 1.26.4, no external Go deps)
├── go.sum
└── Makefile                  # Convenience targets (see caveats below)
```

---

## Architecture

CodePilot indexes Go repositories into a persisted local index, then serves deterministic code tools, hybrid retrieval, a bounded ReAct agent, an HTTP API, and an MCP stdio server from that index:

```text
Repository Filesystem
        │
        ▼
RepositoryScanner (os.OpenRoot, regular .go files only,
                   in-repo symlinks allowed, escaping symlinks skipped)
        │
        ▼
ChangeDetector (SHA-256 snapshot hashing & manifest diffing;
                unchanged files skip re-embedding)
        │
        ▼
CodeChunker (go/parser + go/ast; extracts struct, function, and method only)
        │
        ▼
Concurrent Embedder (Ollama qwen3-embedding, 4096-dim by default)
        │
        ▼
FilesystemIndexStore (schema v2: index.json metadata + immutable
                      vectors.<32-hex>.bin sidecars, float32 default /
                      float64 selectable via SetVectorDType,
                      two-phase write -> Sync -> Close -> Rename -> syncDir,
                      exclusive advisory index.lock, safe GC & stale temp cleanup)
        │
        ▼
Retrieval & Graph Engine
  ├── Dense Cosine Vector Search (linear scan; loaded into []float64 in memory)
  ├── Lexical Scorer (weighted token overlap: name=5, parent=2, text=1;
  │                   precomputed immutable inverted postings in LexicalIndex)
  ├── Optional Pre-Fusion Abstention (MinSemanticScore, default 0 / disabled)
  ├── RRF Fusion (k = 60)
  ├── 1-Hop Relationship Graph (parent struct + caller/callee links)
  └── DirectFirst Evidence Selector (MaxChunks = 5)
        │
        ▼
Unified Interfaces (shared RuntimeMetrics collector)
  ├── CLI (cmd/codepilot; configurable -no-think, -llm-timeout, -agent-timeout)
  ├── HTTP API & Web Console (cmd/codepilot-server, loopback 127.0.0.1:8080)
  └── MCP Server over stdio (protocol 2024-11-05)
```

---

## Reproducing the Project Locally

The shortest working path from a fresh clone to indexing, launching the UI, and running MCP:

### Prerequisites
- **Go `1.26.4`** (matches [go.mod](go.mod))
- **Node.js `22`** (only required if rebuilding the frontend in `web/`)
- **Ollama** running locally at `http://localhost:11434` with:
  - Embedding model: `qwen3-embedding` (4096-dim)
  - Chat/agent model: `qwen3:8b`

```bash
# 1. Start Ollama and pull required models (if not already present)
ollama pull qwen3-embedding
ollama pull qwen3:8b

# 2. Build both Go binaries
make build
# Output: bin/codepilot and bin/codepilot-server

# 3. Index a Go repository
./bin/codepilot index --verbose /path/to/repository

# 4. Launch the HTTP API and Web Console (loopback only: 127.0.0.1:8080)
./bin/codepilot-server --port 8080 /path/to/repository
# Open http://127.0.0.1:8080 in your browser

# 5. Run the MCP server over stdio against the same indexed repository
./bin/codepilot-server -mcp /path/to/repository
```

> **Note:** CodePilot has **no** environment variables for overriding the Ollama URL or model names. Both binaries use `http://localhost:11434`, `qwen3-embedding` (`4096` dimensions), and `qwen3:8b` as compiled defaults. Persisted indexes live under `os.UserCacheDir()/codepilot/<sha256-of-repo-root>` (`~/Library/Caches/codepilot/...` on macOS, `$XDG_CACHE_HOME/codepilot/...` or `~/.cache/codepilot/...` on Linux).

---

## CLI Commands & Flags

### `codepilot` (`cmd/codepilot`)
Global flag: `--verbose` (or `-v`) enables structured JSON logging to `stderr`.

```bash
# Incrementally index a repository
./bin/codepilot index [--verbose] /path/to/repository

# Ask a source-grounded question
./bin/codepilot ask [-no-think] [-llm-timeout 120s] /path/to/repository "How are HTTP routes registered and handled?"

# Run autonomous multi-step ReAct agent (default max steps: 6, cap: 12; preserves partial traces on timeout/error)
./bin/codepilot agent [-no-think] [-llm-timeout 120s] [-agent-timeout 2m] /path/to/repository "Find where tokens are verified"

# Execute a deterministic tool directly (arguments must be JSON)
./bin/codepilot tool /path/to/repository list_files
./bin/codepilot tool /path/to/repository find_symbol '{"name":"ValidateToken"}'
./bin/codepilot tool /path/to/repository find_callers '{"function_name":"handleHTTPRequest"}'
./bin/codepilot tool /path/to/repository get_file_outline '{"path":"gin.go"}'

# Run retrieval evaluation & regression gate
./bin/codepilot eval /path/to/repository

# Start MCP server over stdio
./bin/codepilot mcp /path/to/repository

# Start web observability console (binds 127.0.0.1)
./bin/codepilot ui --port 8080 /path/to/repository
```

### `codepilot-server` (`cmd/codepilot-server`)
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--host` | `127.0.0.1` | Host interface to bind for HTTP API & Web Console |
| `--port` | `8080` | Port to listen on |
| `--mcp` | `false` | Run MCP server over stdio instead of HTTP |
| `--verbose` | `false` | Enable structured JSON logging to `stderr` |

`codepilot-server` automatically runs `Index` on startup **only** when no persisted index exists (`ErrIndexNotFound`). Corrupted indexes (`ErrCorruptedIndex`), configuration mismatches (`ErrIndexConfigMismatch`), and permission/I/O errors fail closed without re-indexing.

### Default Indexing Configuration (`indexer.DefaultIndexConfig()`)
| Field | Default | Notes |
| :--- | :--- | :--- |
| `SchemaVersion` | `1` | Checked on load (`ErrCorruptedIndex` on mismatch) |
| `ChunkerVersion` | `"go-ast-v1"` | Part of `IndexConfigFingerprint` |
| `EmbeddingModel` | `"qwen3-embedding"` | Part of `IndexConfigFingerprint` |
| `EmbeddingDimension` | `4096` | Verified on index and load |
| `IncludeTests` | `false` | Excludes `*_test.go` by default |
| `ExcludedDirectories` | `[".git", "vendor"]` | `.git` is always excluded |
| `EmbedWorkers` | `4` | Clamped to `[1, 32]` |
| `ParseWorkers` | `runtime.NumCPU()` | Clamped to `[1, 16]` |

---

## Benchmarks & Real-World Evaluation

### Performance Progress (Mock Embedder `dim=4096`, `Apple M3`, `darwin/arm64`, Go `1.26.4`)

Mock-model timings isolate indexing/retrieval/orchestration overhead and are **not** live Ollama inference latencies. See [docs/benchmarks.md](docs/benchmarks.md) for full tables and reproduction commands.

- **Phase 4.1 — Precomputed Lexical Inverted Postings (`200` files / `800` chunks):**
  - `lexical_top5`: `5.31–5.54 ms` / `42,958 allocs` → **`8.17–10.38 µs` / `26 allocs`** (~530–650× faster, ~1,652× fewer allocs)
  - `hybrid_top5`: `8.85–8.90 ms` / `~43,000 allocs` → **`3.42–3.49 ms` / `55 allocs`** (~2.55× faster, ~782× fewer allocs)
  - `tool_search_code`: `2.16–2.17 ms` / `10,869 allocs` → **`0.88–0.89 ms` / `88 allocs`** (~2.45× faster)
- **Phase 4.2 — Generation-Based Binary Vector Storage v2 (`float64` measured vs G3.4 v1 JSON):**
  - `500` files / `2,000` chunks total disk: `165.8 MiB` JSON → **`63.03 MiB`** (`0.53 MiB` meta + `62.50 MiB` bin, ~2.63× smaller)
  - `500` files `incremental_unchanged`: `1,277–1,322 ms` → **`51.1–59.9 ms`** (~23–25× faster)
  - Real `codepilot` repo (`31` / `333`): `26.48 MiB` JSON → **`10.71 MiB`** (`0.30 MiB` meta + `10.41 MiB` bin, ~2.47× smaller)
- **Phase 4.4 — `float32` Default Switch:** cuts `vectors.<32-hex>.bin` sidecars ~50% further (`16 KiB`/chunk vs `32 KiB`/chunk at `dim=4096`). Full `float64` write precision remains selectable via `(*FilesystemIndexStore).SetVectorDType("float64")`.

### Real-World Retrieval & Agent Evaluation (Phase 4.3, Live Ollama)

Evaluated on 3 pinned Go repositories (`gorilla/mux`, `codepilot` self-eval labelled separately, `uber-go/zap`; 99 files, 1,126 chunks, 66 frozen queries with strict `(source_file, name)` matching). See [docs/evaluation.md](docs/evaluation.md) and [docs/phase44-report.md](docs/phase44-report.md).

- **External repos (`mux` + `zap`, `hybrid_full`):** `R@1=0.498`, `R@3=0.688`, `R@5=0.808`, `MRR=0.747`, `Neg>0=100%` (before opt-in `MinSemanticScore`).
- **Weakest category:** external `behavior` scored `R@1=0.000`, `R@3=0.250`, `R@5=0.417`, `MRR=0.186` (diagnosed read-only in [docs/phase44-report.md](docs/phase44-report.md): stripped Go doc comments, struct-beats-method ranking, RRF dilution, vocabulary mismatch).
- **`float32` vs `float64`:** `0` ranking diffs and identical metrics across all 1,126 real `qwen3-embedding:latest` chunks and 66 queries (empirical evidence on 3 Go repos / 1 model, not a universal guarantee).
- **Live `qwen3:8b` agent baseline:** `3/12` completed with exact citations and zero unsupported claims; `9/12` failed due to execution timeouts under default `100s`/`2m` thinking-model latencies (Phase 4.4 added `-no-think`, `-llm-timeout`, `-agent-timeout`, and partial trace preservation).

---

## Observability Console

The React 19 / TypeScript console in `web/` serves three views (**Workspace**, **Retrieval Inspector**, **Agent Trace Inspector**) and polls `/api/workspace` and `/api/stats`:
- Live `/api/stats` reports real concurrency-safe counters and nearest-rank retrieval latency percentiles (`p50` ≥ 1 sample, `p95` ≥ 20 samples, `p99` ≥ 100 samples; `null` otherwise).
- `/api/retrieve` returns `combinedScore` (real fused RRF score) and `null` for `semanticScore`/`lexicalScore` (no fabricated per-modality scores or ranks).
- The **Traces** tab currently displays static demo data (`web/src/mockData.ts` `mockTraces`) — there is no live trace API endpoint yet.
- When the server is unreachable, the UI falls back to standalone demo data in `web/src/mockData.ts`.
- Pre-built static assets are committed in `web/dist/` and served automatically by both binaries.

---

## Verification, CI & Makefile Caveats

Authoritative verification commands:
```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -race -count=1 ./...
go build -o bin/codepilot ./cmd/codepilot
go build -o bin/codepilot-server ./cmd/codepilot-server
(cd web && npm ci && npm run build)
```

**`Makefile` caveats (documented, not modified in Gate 3):**
- `make test` and `make test-race` run `./internal/... ./test/benchmarks/...` and **omit `./cmd/...`** (use `go test -race -count=1 ./...` to include HTTP, CLI, and G3.5 integration tests).
- `make bench` runs `-run 'Benchmark|Scale'`, which skips `BenchmarkG34_*` (use `-bench=...` as shown in [docs/benchmarks.md](docs/benchmarks.md)).
- `make ui-build` runs `npm install` rather than `npm ci`.
- `make clean` removes `web/dist/`, which is tracked in git.

**CI status:** [.github/workflows/ci.yml](.github/workflows/ci.yml) runs on pushes and pull requests to `main` (Go `go.mod` version + formatting, vet, tests, race tests, builds; Node `22` `npm ci && npm run build`) with `permissions: contents: read`. Verified green across PR #1–#5 on GitHub Actions; updated to Node 24-native action versions (`actions/checkout@v5`, `actions/setup-go@v6`, `actions/setup-node@v5`) in Phase 4.5.

---

## Security & Limitations Summary

- Designed for **local loopback use (`127.0.0.1`)** with Host/Origin validation, JSON `Content-Type` enforcement, strict trailing-JSON rejection, and `1 MiB` request limits. No authentication is implemented; non-loopback/wildcard binding is operator opt-in and unsafe on untrusted networks.
- Scanner, reader, and `read_file` enforce repository confinement via `os.OpenRoot` and require regular files before `open(2)`. Legacy custom `FileHasher` implementations (without `BytesHasher`) are not root-confined.
- Go chunking extracts `struct`, `function`, and `method` declarations only (no interfaces, aliases, consts/vars, or comments).
- MCP was validated via a **real compiled `codepilot-server -mcp` subprocess and protocol-level stdio client** (not externally validated with MCP Inspector).
- A demo recording has not been captured in-repository.

See [docs/security-and-limitations.md](docs/security-and-limitations.md) for the complete list (note: the earlier `vite`/`semver` advisories in `web/package-lock.json` were patched in `ff38441`; `npm audit` reports `0` vulnerabilities).
