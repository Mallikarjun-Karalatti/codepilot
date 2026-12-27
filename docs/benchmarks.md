# Benchmarks & Methodology (G3.4 Baselines)

All numbers below come from reproducible runs of [test/benchmarks/g34_benchmarks_test.go](../test/benchmarks/g34_benchmarks_test.go) on commit `91368aa`. **No production optimizations have been applied yet** — these are baseline measurements.

---

## Environment & Models

| Property | Value |
| :--- | :--- |
| CPU | `Apple M3` (`8` cores) |
| Memory | `16 GiB` (`17179869184` bytes) |
| OS / Arch | `darwin/arm64` (`Darwin 27.2.0`) |
| Go version | `go1.26.4` |
| Embedder | **Mock only** — `deterministicMockEmbedder{dim: 4096}` (no live Ollama calls) |
| LLM | **Mock only** — `benchMockLLMClient` (no live Ollama calls) |

> **Important:** Do **not** compare mock-model timings to real Ollama inference latencies. Live Ollama embedding and generation latencies were **not** measured in G3.4.

---

## Reproducing the Benchmarks

```bash
# Indexing benchmarks (cold, unchanged incremental, 1-file modified, real repo)
go test -run='^$' \
  -bench='BenchmarkG34_ColdVsIncrementalIndexing|BenchmarkG34_RealRepoColdIndex' \
  -benchmem -benchtime=2x -count=3 ./test/benchmarks

# Retrieval, tool, and mock agent orchestration benchmarks
go test -run='^$' \
  -bench='BenchmarkG34_Retrieval|BenchmarkG34_AgentAndToolOverhead' \
  -benchmem -benchtime=500ms -count=3 ./test/benchmarks
```

### Methodology Notes
- Every benchmark calls `b.ReportAllocs()` and `b.ResetTimer()` after setup.
- Cold benchmarks allocate a fresh empty `b.TempDir()` index store inside the loop so each iteration measures a true cold index.
- `incremental_1_file_modified` writes unique file content and advances `mtime` via `os.Chtimes` on every measured iteration.
- **Synthetic dataset:** generated multi-package Go repos with `4` chunks per file (`1` struct, `2` methods, `1` helper function).
- **Real dataset:** CodePilot's own repository excluding `.git`, `vendor`, and `web` (`30` `.go` files, `317` chunks).
- `BenchmarkG34_AgentAndToolOverhead/agent_2step_mock_llm` executes a real 2-step ReAct loop including `tools.ExecuteTool("find_symbol", ...)` against the mock LLM HTTP client and asserts `res.Completed`.

---

## Baseline Results (`-count=3` ranges)

### 1. Cold vs Incremental Indexing (Synthetic, `dim=4096`, mock embedder)

| Files / Chunks | Mode | Time / op | Throughput | Disk `index.json` | Bytes / op | Allocs / op |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: |
| 50 / 200 | `cold` | `62.4–82.7 ms` | `605–802 files/s`, `2,419–3,206 chunks/s` | `16.58 MiB` | `58.6–92.2 MB` | `12,166–12,188` |
| 50 / 200 | `incremental_unchanged` | `121.3–122.0 ms` | — | — | `43.6 MB` | `6,131–6,134` |
| 50 / 200 | `incremental_1_file_modified` | `180.5–211.5 ms` | — | — | `94.6 MB` | `6,480–6,485` |
| 200 / 800 | `cold` | `235.4–268.9 ms` | `744–850 files/s`, `2,975–3,398 chunks/s` | `66.32 MiB` | `234.2–368.5 MB` | `47,648–47,676` |
| 200 / 800 | `incremental_unchanged` | `484.7–490.9 ms` | — | — | `174.2 MB` | `23,925–23,927` |
| 200 / 800 | `incremental_1_file_modified` | `726.7–744.7 ms` | — | — | `378.1–512.3 MB` | `24,729–24,754` |
| 500 / 2,000 | `cold` | `689.5–796.8 ms` | `628–725 files/s`, `2,510–2,901 chunks/s` | `165.8 MiB` | `250.3–787.2 MB` | `118,574–118,631` |
| 500 / 2,000 | `incremental_unchanged` | `1,277–1,322 ms` | — | — | `436.0 MB` | `59,490–59,493` |
| 500 / 2,000 | `incremental_1_file_modified` | `1,867–1,956 ms` | — | — | `1,147 MB` | `61,223–61,229` |

### 2. Real Repository Cold Index (`codepilot`, `dim=4096`, mock embedder)

| Files | Chunks | Time / op | Disk `index.json` | Live Heap (post-GC) | Bytes / op | Allocs / op |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `30` | `317` | `97.0–99.7 ms` | `26.48 MiB` | `32.42 MiB` | `110.4 MB` | `88,926–88,931` |

### 3. Retrieval Latency & Allocations (Synthetic `200` files / `800` chunks, `dim=4096`, mock embedder)

| Mode | Time / op | Bytes / op | Allocs / op |
| :--- | ---: | ---: | ---: |
| `semantic_top5` | `3.45–3.52 ms` | `131,272 B` | `5` |
| `lexical_top5` | `5.31–5.54 ms` | `1,216,645–1,217,759 B` | `42,958` |
| `hybrid_top5` | `8.85–8.90 ms` | `1,355,932–1,357,145 B` | `42,987–43,004` |

### 4. Agent & Tool Overhead (Synthetic `50` files / `200` chunks, mock LLM & embedder)

Keep these three layers separate:
- **Agent orchestration overhead** (mock LLM): `24.3–24.7 µs/op`, `35,795–35,842 B/op`, `410 allocs/op`.
- **Tool execution latency** (no external LLM):
  - `tool_find_symbol`: `8.9–10.4 µs/op`, `8,283 B/op`, `229 allocs/op`.
  - `tool_search_code`: `2.16–2.17 ms/op`, `380,149–380,614 B/op`, `10,869 allocs/op`.
- **Real LLM inference latency**: *not measured in G3.4* (depends on hardware, model quantization, prompt length, and Ollama load).

---

## Identified Bottlenecks (Candidates for Future Optimization)

1. **Lexical re-tokenization per query (High priority)**
   - `HybridEvidenceRetriever.Retrieve` calls `LexicalScorer.Score(question, chunk)` for every chunk on every query, re-tokenizing `Name`, `ParentName`, and `Text` each time.
   - Comparing standalone `lexical_top5` (`5.31–5.54 ms`) against `hybrid_top5` (`8.85–8.90 ms`) gives an **estimated** ~60–61% lexical contribution (not a CPU-profiled measurement) and nearly all heap allocations (`42,958` vs `~43,000` allocs/op).
   - `repo.Lexical` already exists and is a natural candidate for precomputed reuse in a future gate.
2. **JSON `float64` vector persistence (High priority)**
   - Storing `4096`-dim `float64` embeddings as JSON text produces **`~83 KiB/chunk`** (`165.8 MiB` for `500` files / `2,000` chunks).
   - Under a zero-latency mock embedder, decoding and re-encoding that JSON dominates wall time, making `incremental_unchanged` (`~1.3 s`) and `incremental_1_file_modified` (`~1.9 s`) slower than `cold` (`~0.75 s`).
   - Under real Ollama inference, skipping re-embedding saves substantially more wall time than JSON I/O costs.
   - Evaluating binary or `float32` vector storage is deferred to a separate design decision with compatibility/migration tests.

---

## Real Ollama End-to-End Validation (Single Live Run)

Separate from the G3.4 mock benchmarks above, a single live end-to-end validation was executed against `test/fixtures/sample-project` (`3` files: `auth.go`, `database.go`, `user.go`; `15` chunks) using local Ollama (`http://localhost:11434`):

- **Models:** `qwen3-embedding:latest` (`4.7 GB`, Q4_K_M, `4096` dim) and `qwen3:8b` (`5.2 GB`).
- **Note:** A single live run validates end-to-end behavior and inference order of magnitude; it is **not** a statistically reliable performance benchmark.

| Operation | Result | Observed Time |
| :--- | :--- | ---: |
| Cold index (`qwen3-embedding`) | `3` files, `15` chunks (`parse=1ms`, `embed=39.188s`, `persist=31ms`) | `39.222s` |
| Warm unchanged re-index | `3` unchanged, `0` re-embedded, `15` kept | `39ms` |
| `codepilot tool find_callers` | `ValidateToken` → `AuthenticateUser` (`auth.go:10-13`) | — |
| `codepilot eval` (30 queries) | `R@1=0.493`, `R@3=0.927`, `R@5=0.973`, `MRR=0.913`, `NegativeAvgScore=0.032` | — |
| `codepilot ask` (`qwen3:8b`) | Grounded answer citing `database.go:7-9` and `auth.go:10-13` | `~28s` |
| `codepilot agent` (`qwen3:8b`) | 3-step ReAct loop (`search_code` → `find_callers` → `Final Answer`), `Completed: true` | `1m16.296s` |
| `GET /api/retrieve?q=validate%20token&k=3` | #1 `ValidateToken`, #2 `AuthenticateUser`, #3 `AuthService` | `4,025.11 ms` |
| `POST /api/tool` (`find_callers`) | Returned `AuthenticateUser` (`auth.go:10-13`) | `0.086 ms` |

- **Evaluation finding:** `codepilot eval` **failed** the regression gate by `0.007` (`Recall@1 = 0.493 < threshold 0.500`). Exact-identifier queries scored `R@1=1.000`, `MRR=1.000`. Retrieval was intentionally not tuned against this 3-file fixture to force a pass.
- **Takeaway:** Real `qwen3:8b` agent execution took `1m16.296s` compared to `~24.5 µs` mock orchestration overhead in G3.4, and real cold embedding took `39.188s` compared to `39ms` warm re-index — confirming that real model inference dominates end-to-end latency.
