# Phase 4.3 — Real-World Retrieval & Agent Evaluation (Baseline)

This document records the unmodified **Phase 4.3 baseline evaluation** executed on branch `eval/real-world-retrieval` (from `main` at `50890c5`). **No production code was changed** (`internal/telemetry`, `internal/retrieval`, `internal/agent`, and `internal/indexer` remain untouched).

Versioned evaluation inputs:
- Frozen dataset: [test/eval/phase43_dataset.json](../test/eval/phase43_dataset.json)
- Standalone runner (`//go:build ignore`): [test/eval/phase43_runner.go](../test/eval/phase43_runner.go)

Raw JSON output artifacts (`retrieval_results.json`, `embed_*.json`, `agent_*.json`) and cloned external repositories / cached indexes are intentionally kept outside Git.

---

## 1. Environment & Configuration

| Property | Value |
| :--- | :--- |
| Host / OS / Arch | `Apple M3`, `darwin/arm64` |
| Go version | `go1.26.4` |
| Node / npm | `v24.12.0` / `11.6.2` |
| CodePilot baseline commit | `50890c56ad858119f911a337ed88fd44cd2c42f5` (`50890c5`) |
| Embedding model | Ollama `qwen3-embedding:latest` (`Q4_K_M`, `4096` dim, `4.68 GB`) |
| Agent LLM model | Ollama `qwen3:8b` (`Q4_K_M`, `8.2B`, `5.23 GB`, capabilities: `completion`, `tools`, `thinking`) |
| Ollama endpoint | `http://localhost:11434` |
| Persisted index format | `schema_version: 2`, `vector_dtype: "float64"` (default) |
| Indexing concurrency | `EmbedWorkers = 1` (Ollama serializes local inference); default parse workers |
| Retrieval settings | `CandidateLimit = 5`, `RRFK = 60`, `EvidencePolicyDirectFirst`, `MaxChunks = 5` |
| Agent timeouts (default) | `LLMClient` HTTP timeout `100s`; `maxAgentRunDuration` `2m`; `MaxSteps = 6` |

---

## 2. Pinned Corpus & Cold Embedding

| Repo | Tier | Self-Eval? | URL | License | Pinned Commit SHA | Excluded Dirs | Files / Chunks | Parse | Cold Embed | Persist | Disk (`meta` / `vec`) |
| :--- | :--- | :---: | :--- | :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: |
| `gorilla/mux` | Small | No | `https://github.com/gorilla/mux.git` | BSD-3-Clause | `db9d1d0073d27a0a2d9a8c1bc52aa0af4374d265` | `.git, vendor` | 6 / 115 | `0ms` | `94,638ms` | `34ms` | `3.65 MiB` (`0.05` / `3.59`) |
| `codepilot` | Medium | **Yes** | `https://github.com/Mallikarjun-Karalatti/codepilot.git` | unspecified (no `LICENSE` file) | `50890c56ad858119f911a337ed88fd44cd2c42f5` | `.git, vendor, web, test` | 28 / 318 | `4ms` | `497,332ms` | `71ms` | `10.23 MiB` (`0.30` / `9.94`) |
| `uber-go/zap` | Large | No | `https://github.com/uber-go/zap.git` | MIT | `4892335e05f14bce8a98a69a577fcf3844a42623` | `.git, vendor` | 65 / 693 | `7ms` | `382,281ms` | `136ms` | `21.91 MiB` (`0.25` / `21.66`) |

Total corpus: **99 files, 1,126 chunks, 35.79 MiB** persisted (`schema_version=2`, `float64`).

**Query embedding cache:** All 66 unique query strings were embedded once via `qwen3-embedding:latest` in `10.447s`. Cold embedding latency above is strictly separated from warm retrieval latency below.

---

## 3. Dataset Design & Strict Matching Rule

- **66 queries total** (22 per repository: 18 positive + 4 unanswerable), covering all 7 archetypes:
  - `identifier` (3/repo)
  - `behavior` (3/repo)
  - `caller_callee` (3/repo)
  - `cross_file` (3/repo)
  - `structural` (3/repo)
  - `ambiguous` (3/repo)
  - `unanswerable` (4/repo, `expected: []`)
- **Frozen before evaluation:** Every query, category, and expected `(source_file, name)` list was written and verified (`missing_refs=0`) before any comparative retrieval results were examined.
- **Strict `(source_file, name)` matching:** Paths are slash-normalized relative paths (`filepath.ToSlash`, trimmed `./`). There is **no fallback to name-only matching** when a source file is missing or mismatched. Duplicate symbol names exist heavily across real Go code (`mux`: 14 duplicates including `Match` × 8; `codepilot`: 38 duplicates including `browserSecurityMiddleware` × 2; `zap`: heavy reuse of `Write`, `Sync`, `With`, `Check`).
- **Self-evaluation separation:** `codepilot` is always reported separately from the external repositories (`mux` and `zap`) so familiarity with CodePilot's codebase cannot conceal weak external performance.
- **Diagnostic `name_only` row:** Included solely to measure how much name-only matching inflates reported scores; `internal/telemetry/evaluator.go` was not modified.

---

## 4. Retrieval Evaluation Results

All comparisons (`semantic`, `lexical`, `hybrid_rrf` before graph expansion, `hybrid_full` production `Retrieve()`) use the **exact same cached query vectors**.

### 4.1 Per-Repository Results

#### `gorilla/mux` (small, external — 22 queries: 18 positive, 4 negative)

| Mode | DType | Match Mode | R@1 | R@3 | R@5 | MRR | NegAvg | Neg>0 | Warm Mean |
| :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `semantic` | `float64` | `file_and_name` | 0.417 | 0.704 | 0.861 | 0.722 | 0.2076 | 100% | `511 µs` |
| `semantic` | `float32` | `file_and_name` | 0.417 | 0.704 | 0.861 | 0.722 | 0.2076 | 100% | `510 µs` |
| `lexical` | `float64` | `file_and_name` | 0.519 | 0.704 | 0.778 | 0.731 | 10.1431 | 100% | `10 µs` |
| `hybrid_rrf` | `float64` | `file_and_name` | 0.574 | 0.787 | 0.843 | 0.844 | 0.0202 | 100% | `520 µs` |
| `hybrid_full` | `float64` | `file_and_name` | 0.574 | 0.787 | 0.843 | 0.826 | 0.0202 | 100% | `521 µs` |
| `hybrid_full` | `float32` | `file_and_name` | 0.574 | 0.787 | 0.843 | 0.826 | 0.0202 | 100% | `522 µs` |
| `hybrid_full` | `float64` | `name_only` *(diagnostic)* | 0.583 | 0.806 | 0.861 | 0.826 | 0.0202 | 100% | `521 µs` |

#### `codepilot` (medium, **self-evaluation** — 22 queries: 18 positive, 4 negative)

| Mode | DType | Match Mode | R@1 | R@3 | R@5 | MRR | NegAvg | Neg>0 | Warm Mean |
| :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `semantic` | `float64` | `file_and_name` | 0.463 | 0.713 | 0.759 | 0.731 | 0.3816 | 100% | `1,415 µs` |
| `semantic` | `float32` | `file_and_name` | 0.463 | 0.713 | 0.759 | 0.731 | 0.3816 | 100% | `1,414 µs` |
| `lexical` | `float64` | `file_and_name` | 0.398 | 0.731 | 0.769 | 0.699 | 21.5743 | 100% | `13 µs` |
| `hybrid_rrf` | `float64` | `file_and_name` | 0.463 | 0.685 | 0.843 | 0.738 | 0.0321 | 100% | `1,424 µs` |
| `hybrid_full` | `float64` | `file_and_name` | 0.463 | 0.704 | 0.843 | 0.738 | 0.0321 | 100% | `1,428 µs` |
| `hybrid_full` | `float32` | `file_and_name` | 0.463 | 0.704 | 0.843 | 0.738 | 0.0321 | 100% | `1,428 µs` |
| `hybrid_full` | `float64` | `name_only` *(diagnostic)* | 0.537 | 0.704 | 0.870 | 0.794 | 0.0321 | 100% | `1,428 µs` |

*Name-only inflation on `codepilot`:* `+0.074` R@1 (`0.537` vs true `0.463`) and `+0.056` MRR (`0.794` vs true `0.738`), driven by duplicated helper/middleware names across `cmd/codepilot` and `cmd/codepilot-server`.

#### `uber-go/zap` (large, external — 22 queries: 18 positive, 4 negative)

| Mode | DType | Match Mode | R@1 | R@3 | R@5 | MRR | NegAvg | Neg>0 | Warm Mean |
| :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `semantic` | `float64` | `file_and_name` | 0.426 | 0.662 | 0.736 | 0.685 | 0.3051 | 100% | `3,087 µs` |
| `semantic` | `float32` | `file_and_name` | 0.426 | 0.662 | 0.736 | 0.685 | 0.3051 | 100% | `3,086 µs` |
| `lexical` | `float64` | `file_and_name` | 0.366 | 0.560 | 0.634 | 0.579 | 14.6683 | 100% | `22 µs` |
| `hybrid_rrf` | `float64` | `file_and_name` | 0.421 | 0.569 | 0.773 | 0.669 | 0.0164 | 100% | `3,107 µs` |
| `hybrid_full` | `float64` | `file_and_name` | 0.421 | 0.588 | 0.773 | 0.669 | 0.0164 | 100% | `3,111 µs` |
| `hybrid_full` | `float32` | `file_and_name` | 0.421 | 0.588 | 0.773 | 0.669 | 0.0164 | 100% | `3,108 µs` |
| `hybrid_full` | `float64` | `name_only` *(diagnostic)* | 0.421 | 0.616 | 0.801 | 0.696 | 0.0164 | 100% | `3,111 µs` |

*Name-only inflation on `zap`:* `+0.028` R@3, `+0.028` R@5 (`0.801` vs true `0.773`), and `+0.027` MRR.

### 4.2 Aggregate Results (`file_and_name`)

| Scope | Mode | DType | R@1 | R@3 | R@5 | MRR | NegAvg | Neg>0 | Warm Mean |
| :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **External only** (`mux` + `zap`, 44 queries) | `semantic` | `float64` | 0.421 | 0.683 | 0.799 | 0.704 | 0.2563 | 100% | `1,799 µs` |
| **External only** (`mux` + `zap`, 44 queries) | `semantic` | `float32` | 0.421 | 0.683 | 0.799 | 0.704 | 0.2563 | 100% | `1,798 µs` |
| **External only** (`mux` + `zap`, 44 queries) | `lexical` | `float64` | 0.442 | 0.632 | 0.706 | 0.655 | 12.4057 | 100% | `16 µs` |
| **External only** (`mux` + `zap`, 44 queries) | `hybrid_rrf` | `float64` | 0.498 | 0.678 | 0.808 | 0.756 | 0.0183 | 100% | `1,813 µs` |
| **External only** (`mux` + `zap`, 44 queries) | `hybrid_full` | `float64` | 0.498 | 0.688 | 0.808 | 0.747 | 0.0183 | 100% | `1,816 µs` |
| **External only** (`mux` + `zap`, 44 queries) | `hybrid_full` | `float32` | 0.498 | 0.688 | 0.808 | 0.747 | 0.0183 | 100% | `1,815 µs` |
| **All 3 repos** (66 queries) | `semantic` | `float64` | 0.435 | 0.693 | 0.785 | 0.713 | 0.2981 | 100% | `1,671 µs` |
| **All 3 repos** (66 queries) | `semantic` | `float32` | 0.435 | 0.693 | 0.785 | 0.713 | 0.2981 | 100% | `1,670 µs` |
| **All 3 repos** (66 queries) | `lexical` | `float64` | 0.427 | 0.665 | 0.727 | 0.670 | 15.4619 | 100% | `15 µs` |
| **All 3 repos** (66 queries) | `hybrid_rrf` | `float64` | 0.486 | 0.681 | 0.819 | 0.750 | 0.0229 | 100% | `1,684 µs` |
| **All 3 repos** (66 queries) | `hybrid_full` | `float64` | 0.486 | 0.693 | 0.819 | 0.744 | 0.0229 | 100% | `1,687 µs` |
| **All 3 repos** (66 queries) | `hybrid_full` | `float32` | 0.486 | 0.693 | 0.819 | 0.744 | 0.0229 | 100% | `1,686 µs` |

### 4.3 Category Breakdown (`hybrid_full float64`, External Only: `mux` + `zap`)

| Category | n | R@1 | R@3 | R@5 | MRR |
| :--- | ---: | ---: | ---: | ---: | ---: |
| `identifier` | 6 | 1.000 | 1.000 | 1.000 | 1.000 |
| `caller_callee` | 6 | 0.389 | 0.806 | 0.861 | 0.917 |
| `cross_file` | 6 | 0.347 | 0.569 | 0.736 | 0.917 |
| `ambiguous` | 6 | 0.667 | 0.833 | 1.000 | 0.756 |
| `structural` | 6 | 0.583 | 0.667 | 0.833 | 0.708 |
| `behavior` | 6 | **0.000** | **0.250** | **0.417** | **0.186** |

**Notable observations (not modified in this baseline):**
- **`behavior` weakness:** Zero top-1 hits across all 6 external behavior queries (and all 3 `codepilot` behavior queries as well). Inspection of misses shows parent struct chunks (`Router`, `MCPServer`, `IncrementalIndexer`, `contextObserver`) and unindexed Go doc comments frequently outrank the implementing method (e.g., `mux-05` ranks `Router` above `ServeHTTP`; `zap-04` returns `counter`/`newCounters` instead of `IncCheckReset`/`Check`; `zap-06` misses `NewTee`/`Write`; `cp-06` misses `Detect`).
- **No abstention on unanswerable queries:** Every unanswerable query across all 3 repositories and all retrieval modes returned 5 positive-scoring chunks (`Neg>0 = 100%`). No minimum similarity or abstention threshold currently exists.
- **Graph expansion trade-off:** Comparing `hybrid_full` against `hybrid_rrf` shows a small R@3 gain (`+0.010` external, `+0.012` all) alongside a small MRR decrease (`-0.009` external, `-0.006` all).
- **Warm latency profile:** Lexical scoring takes `10–22 µs` across 115–693 chunks; brute-force 4096-dim `float64` cosine search accounts for >98% of warm hybrid latency (`0.52 ms` → `1.43 ms` → `3.11 ms`).

---

## 5. `float32` vs `float64` Comparison

Quantizing the cached `float64` document embeddings to `float32` (no re-embedding, identical live `float64` query vectors):

| Repo | Chunks | `max \|1 - cos(v64, v32)\|` | `max \|cos64 - cos32\|` | Rank Diffs (sem / hybrid) | R@1 / R@3 / R@5 / MRR / NegAvg Delta |
| :--- | ---: | ---: | ---: | :---: | :---: |
| `mux` | 115 | `5.329e-15` | `1.440e-09` | `0 / 0` | `0.000` |
| `codepilot` | 318 | `6.661e-15` | `1.953e-09` | `0 / 0` | `0.000` |
| `zap` | 693 | `6.439e-15` | `1.902e-09` | `0 / 0` | `0.000` |

Across **1,126 real `qwen3-embedding:latest` chunks** and **66 queries**, `float32` produced zero ranking differences and identical evaluation metrics in both semantic and hybrid modes.

*Caveat:* This is empirical evidence across three Go repositories (115–693 chunks) and one embedding model (`qwen3-embedding:latest`), not a universal guarantee for all models, dimensions, or corpora. `float64` remains the production default in this baseline.

---

## 6. Real `qwen3:8b` Agent Evaluation (12 Tasks)

Four tasks per repository (`identifier`, `caller_callee`, `cross_file`, `unanswerable`) executed via unmodified `CodePilotAgent` + `CodePilotTools` against live Ollama `qwen3:8b`:

| Task | Repo | Category | Completed | Steps* | Tools Used | Elapsed | Outcome / Evidence Check |
| :--- | :--- | :--- | :---: | :---: | :--- | ---: | :--- |
| `mux-03` | `mux` | `identifier` | **Yes** | 2 | `find_symbol` | `38.2s` | Exact (`test_helpers.go:17-19`), 0 unsupported claims |
| `mux-07` | `mux` | `caller_callee` | **Yes** | 3 | `find_symbol`, `read_file` | `89.2s` | Exact (`middleware.go:58`), 0 unsupported claims |
| `mux-10` | `mux` | `cross_file` | No | 0* | — | `100.0s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |
| `mux-19` | `mux` | `unanswerable` | No | 0* | — | `122.2s` | **Execution timeout:** `maxAgentRunDuration` (`2m`) deadline exceeded |
| `cp-03` | `codepilot` | `identifier` | **Yes** | 2 | `find_symbol` | `36.8s` | Exact (`internal/indexer/vector_file.go:181-314`), 0 unsupported claims |
| `cp-07` | `codepilot` | `caller_callee` | No | 0* | — | `120.0s` | **Execution timeout:** step 2 `maxAgentRunDuration` (`2m`) deadline exceeded |
| `cp-10` | `codepilot` | `cross_file` | No | 0* | — | `100.1s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |
| `cp-19` | `codepilot` | `unanswerable` | No | 0* | — | `100.0s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |
| `zap-03` | `zap` | `identifier` | No | 0* | — | `120.0s` | **Execution timeout:** step 2 `maxAgentRunDuration` (`2m`) deadline exceeded |
| `zap-07` | `zap` | `caller_callee` | No | 0* | — | `100.1s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |
| `zap-10` | `zap` | `cross_file` | No | 0* | — | `100.0s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |
| `zap-19` | `zap` | `unanswerable` | No | 0* | — | `100.0s` | **Execution timeout:** step 1 `LLMClient` `100s` HTTP timeout (`awaiting headers`) |

*\*`steps=0` on timed-out runs because `CodePilotAgent.Run` returns `(nil, err)` on failure, discarding completed intermediate steps (both `cp-07` and `zap-03` reached step 2 before hitting the deadline).*

**Interpretation:**
- **9 of 12 failures are execution timeouts, not reasoning failures.** `qwen3:8b` is a thinking model, `ChatRequest` does not expose/pass an optional Ollama `think` setting, and both `defaultClientHTTPTimeout` (`100s`) and `maxAgentRunDuration` (`2m`) are hardcoded.
- Do **not** treat `3/12` (25%) as a measure of agent reasoning quality.
- On the 3 completed tasks, all cited files, line ranges, and code quotes were verified exact against source with **zero unsupported claims**.
- Unanswerable-query abstention could not be evaluated on the agent because all 3 unanswerable tasks timed out on step 1.

---

## 7. Known Limitations

1. **Small query sample per category:** 6 queries per category on external repos (3 per repo) and 4 unanswerable queries per repo; results highlight clear failure modes rather than narrow statistical differences.
2. **CodePilot self-evaluation bias:** `codepilot` results are kept separate from external repos because familiarity with its implementation can influence query wording.
3. **Single embedding and LLM model:** Only `qwen3-embedding:latest` (`4096` dim) and `qwen3:8b` were tested locally via Ollama.
4. **No live retrieval abstention:** `Neg>0 = 100%` reflects current production behavior without a similarity/evidence floor.
5. **Agent sample truncated by timeouts:** Only 3/12 agent runs completed; unanswerable abstention and multi-file agent quality remain unmeasured under real thinking-model latency.
6. **Hardware-specific cold timings:** Cold embedding and LLM timings reflect an Apple M3 Air (`16 GiB` unified memory) running local Ollama.

---

## 8. Reproducing This Evaluation

### Prerequisites
- Go `1.26.4`
- Local Ollama running at `http://localhost:11434` with:
  ```bash
  ollama pull qwen3-embedding:latest
  ollama pull qwen3:8b
  ```
- External workspace directories outside the CodePilot repository (e.g. `REPOS=/tmp/p43-repos`, `IDX=/tmp/p43-indexes`, `OUT=/tmp/p43-results`).

### 1. Clone and pin external repositories
```bash
mkdir -p "$REPOS" "$IDX" "$OUT"
git clone https://github.com/gorilla/mux.git "$REPOS/mux"
git -C "$REPOS/mux" checkout db9d1d0073d27a0a2d9a8c1bc52aa0af4374d265
git clone https://github.com/uber-go/zap.git "$REPOS/zap"
git -C "$REPOS/zap" checkout 4892335e05f14bce8a98a69a577fcf3844a42623
```

### 2. Validate dataset references (no Ollama required)
```bash
go run test/eval/phase43_runner.go -mode=validate -codepilot-root=. -repos-dir="$REPOS"
```

### 3. Embed all three repositories once into cached v2 `float64` indexes
```bash
for r in mux codepilot zap; do
  go run test/eval/phase43_runner.go -mode=embed -repo="$r" \
    -codepilot-root=. -repos-dir="$REPOS" -index-dir="$IDX" -out-dir="$OUT"
done
```

### 4. Run cached retrieval evaluation (`semantic` / `lexical` / `hybrid`, `float64` vs `float32`)
```bash
go run test/eval/phase43_runner.go -mode=eval \
  -codepilot-root=. -repos-dir="$REPOS" -index-dir="$IDX" -out-dir="$OUT"
```

### 5. Run the 12 real `qwen3:8b` agent tasks
```bash
for r in mux codepilot zap; do
  go run test/eval/phase43_runner.go -mode=agent -repo="$r" \
    -codepilot-root=. -repos-dir="$REPOS" -index-dir="$IDX" -out-dir="$OUT"
done
```
