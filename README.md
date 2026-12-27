# CodePilot v1.0.0

> A zero-dependency (Go stdlib only) code intelligence engine, incremental Go AST indexer, hybrid retrieval pipeline, ReAct agent, Model Context Protocol (MCP) stdio server, and React/TypeScript observability console built in **pure Go** (Go 1.26.4).

[![Go Version](https://img.shields.io/badge/go-1.26.4-00ADD8?style=flat&logo=go)](go.mod)
[![Zero Dependencies](https://img.shields.io/badge/backend%20dependencies-0%20(stdlib%20only)-success)](go.mod)
[![UI: React + Vite](https://img.shields.io/badge/console-React%2019%20%2B%20TypeScript-blue)](web)

**Documentation:**
- [HTTP API & MCP Reference](docs/api-and-mcp.md)
- [Benchmarks & Methodology (G3.4 Baselines)](docs/benchmarks.md)
- [Security Boundaries & Known Limitations](docs/security-and-limitations.md)

---

## Repository Layout

```text
codepilot/
├── .github/workflows/ci.yml  # GitHub Actions CI (configured; not yet run remotely)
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
FilesystemIndexStore (atomic write -> Sync -> Close -> Rename -> syncDir,
                      exclusive index.lock, stale temp cleanup >= 1h)
        │
        ▼
Retrieval & Graph Engine
  ├── Dense Cosine Vector Search (linear scan over stored float64 vectors)
  ├── Lexical Scorer (weighted token overlap: name=5, parent=2, text=1;
  │                   re-tokenizes chunks per query)
  ├── RRF Fusion (k = 60)
  ├── 1-Hop Relationship Graph (parent struct + caller/callee links)
  └── DirectFirst Evidence Selector (MaxChunks = 5)
        │
        ▼
Unified Interfaces (shared RuntimeMetrics collector)
  ├── CLI (cmd/codepilot)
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
./bin/codepilot ask /path/to/repository "How are HTTP routes registered and handled?"

# Run autonomous multi-step ReAct agent (default max steps: 6, cap: 12)
./bin/codepilot agent /path/to/repository "Find where tokens are verified"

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

## Benchmarks (G3.4 Verified Baselines)

Measured on **Apple M3 (8 cores, 16 GiB RAM, `darwin/arm64`, Go `1.26.4`)** using **deterministic mock embedder (`dim=4096`) and mock LLM** — no live Ollama inference was measured in G3.4. See [docs/benchmarks.md](docs/benchmarks.md) for full tables, commands, and methodology.

| Category | Dataset | Measured Range (`-count=3`) | Allocs / op |
| :--- | :--- | ---: | ---: |
| Cold index | Synthetic `50` files / `200` chunks (mock) | `62.4–82.7 ms` (`16.58 MiB` JSON) | `12,166–12,188` |
| Cold index | Synthetic `500` files / `2,000` chunks (mock) | `689.5–796.8 ms` (`165.8 MiB` JSON) | `118,574–118,631` |
| Incremental unchanged | Synthetic `500` files / `2,000` chunks (mock) | `1,277–1,322 ms` | `59,490–59,493` |
| Real repo cold index | `codepilot` (`30` files / `317` chunks, mock) | `97.0–99.7 ms` (`26.48 MiB` JSON) | `88,926–88,931` |
| Retrieval `semantic_top5` | Synthetic `200` files / `800` chunks (mock) | `3.45–3.52 ms` | `5` |
| Retrieval `lexical_top5` | Synthetic `200` files / `800` chunks (mock) | `5.31–5.54 ms` | `42,958` |
| Retrieval `hybrid_top5` | Synthetic `200` files / `800` chunks (mock) | `8.85–8.90 ms` | `42,987–43,004` |
| Tool `find_symbol` | Synthetic `50` files / `200` chunks (mock) | `8.9–10.4 µs` | `229` |
| Tool `search_code` | Synthetic `50` files / `200` chunks (mock) | `2.16–2.17 ms` | `10,869` |
| Agent 2-step orchestration | Synthetic `50` files / `200` chunks (mock LLM) | `24.3–24.7 µs` | `410` |

**Key baseline findings (not yet optimized):**
- **Lexical scoring** accounts for an *estimated* ~60–61% of mock hybrid retrieval latency (comparing standalone `lexical_top5` vs `hybrid_top5`, not a CPU profile) because `LexicalScorer.Score` re-tokenizes every chunk per query.
- **JSON `float64` vector storage** (`~83 KiB/chunk` at `dim=4096`) dominates indexing I/O when embedding latency is zero, making unchanged incremental runs slower than cold indexing under a mock embedder. With real Ollama embedding latencies, avoiding re-embedding dominates total wall time.
- The `~24.5 µs` agent result measures **mock orchestration overhead only**, not real LLM inference latency.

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

**CI status:** [.github/workflows/ci.yml](.github/workflows/ci.yml) is configured for pushes and pull requests to `main` (Go `go.mod` version + formatting, vet, tests, race tests, builds; Node `22` `npm ci && npm run build`), with `permissions: contents: read`. It has **not yet been verified through a remote GitHub Actions run**.

---

## Security & Limitations Summary

- Designed for **local loopback use (`127.0.0.1`)** with Host/Origin validation, JSON `Content-Type` enforcement, strict trailing-JSON rejection, and `1 MiB` request limits. No authentication is implemented; non-loopback/wildcard binding is operator opt-in and unsafe on untrusted networks.
- Scanner, reader, and `read_file` enforce repository confinement via `os.OpenRoot` and require regular files before `open(2)`. Legacy custom `FileHasher` implementations (without `BytesHasher`) are not root-confined.
- Go chunking extracts `struct`, `function`, and `method` declarations only (no interfaces, aliases, consts/vars, or comments).
- MCP was validated via a **real compiled `codepilot-server -mcp` subprocess and protocol-level stdio client** (not externally validated with MCP Inspector).

See [docs/security-and-limitations.md](docs/security-and-limitations.md) for the complete list (note: the earlier `vite`/`semver` advisories in `web/package-lock.json` were patched in `d019b92`; `npm audit` reports `0` vulnerabilities).
