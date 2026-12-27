# Phase 4.4 — Production Readiness Report

Branch: `hardening/production-readiness` (from `main` at `d24f9d3`).

This report separates:
1. **Fixed findings** implemented in Phase 4.4.
2. **Read-only investigation** of the 6 external `behavior` retrieval misses from Phase 4.3 (no chunker, ranking, or fusion changes made).
3. **Accepted limitations** retained intentionally.
4. **Deferred improvements** requiring separate design approval.

---

## 1. Fixed Findings

### 1.1 Configurable LLM/Agent Timeouts & Explicit Ollama `think` (`a1317ae`)
- **`internal/agent/context_builder.go`:**
  - Added `Think *bool` (`json:"think,omitempty"`) on `ChatRequest` and `LLMClient`. When `nil` (default), the `"think"` field is omitted completely so model/provider defaults are never silently overridden. Supports both explicit `false` and `true`.
  - Added `Timeout time.Duration` on `LLMClient` (used only when `HTTPClient == nil`: `0` defaults to `100s`; negative values return a validation error). When a caller supplies `HTTPClient`, that client is used verbatim and `Timeout` does **not** mutate or override it.
  - Replaced literal `100 * time.Second` in `NewLLMClient` with `defaultClientHTTPTimeout`.
- **`internal/agent/agent.go`:**
  - Added `MaxRunDuration time.Duration` on `CodePilotAgent` (`0` keeps `2m`, negative returns a pre-flight validation error, values above `30m` are capped at `30m`). When the caller's `ctx` already carries a deadline, that deadline takes precedence.
- **`cmd/codepilot/main.go`:**
  - Added `-no-think`, `-llm-timeout` (default `120s`, preserving existing CLI behavior), and `-agent-timeout` (default `2m`, preserving existing agent deadline) flags to `ask` and `agent` subcommands. Non-positive timeout values fail validation.

### 1.2 Partial Agent Trace Preservation (`a1317ae`)
- **`internal/agent/agent.go`:**
  - On post-validation errors (`runCtx.Err()` and `LLM.ChatContext` failure), `CodePilotAgent.Run` now sets `result.Completed = false`, `result.Duration = time.Since(startTime)`, and returns `result, err` instead of `nil, err`.
  - Pre-flight validation errors (nil tools/LLM, empty/oversized goal, negative `MaxRunDuration`) continue returning `nil, err`.
- **`cmd/codepilot/main.go`:**
  - `runAgent` prints any captured intermediate steps when `res != nil` even if `err != nil`.

### 1.3 Opt-In Pre-Fusion Semantic Abstention (`54fabf1`)
- **`internal/retrieval/hybrid_evidence_retriever.go`:**
  - Added `MinSemanticScore float64` (default `0`: disabled, preserving existing behavior identically).
  - Validates finite non-negative values (rejects negative, `NaN`, and `±Inf`).
  - When `MinSemanticScore > 0`, inspects the **highest pre-fusion semantic similarity score** before RRF. If there are no semantic hits or the maximum semantic score is strictly below `MinSemanticScore`, returns an empty slice (`[]EvidenceCandidate{}`).
  - RRF weights, lexical scoring, and graph expansion are unchanged.
- **Threshold caveat:** `0.35` is only an experimental example observed on the two Phase 4.3 external Go repositories (`gorilla/mux` neg max `0.246` / pos min `0.392`; `uber-go/zap` neg max `0.327` / pos min `0.396`). **It is not a universally valid default:** on CodePilot's own self-evaluation, positive (`0.419–0.684`) and negative (`0.259–0.452`) semantic top-1 scores overlap. Thresholds must remain caller-configurable per model and corpus.

### 1.4 Vector Storage Default Switched to `float32` (`94f6e99`)
- **`internal/indexer/index_store.go`:**
  - Default persisted vector dtype switched from `float64` to `float32` (~50% smaller `vectors.<32-hex>.bin` sidecars).
  - Added `(*FilesystemIndexStore).SetVectorDType(name string) error` accepting `"float32"`, `"float64"`, or `""` (reset to default `"float32"`). Decoding always supports both `float32` and `float64`.
- **Empirical basis & disclaimer:**
  - Based on Phase 4.3 evaluation across **3 Go repositories (`gorilla/mux`, `codepilot`, `uber-go/zap`), 1,126 real `qwen3-embedding:latest` chunks (`dim=4096`), and 66 queries**: `0` ranking diffs in both semantic and hybrid modes and identical R@1/3/5, MRR, and NegAvg scores (`max |1 - cos| ≤ 6.66e-15`, `max |cos64 - cos32| ≤ 1.95e-09`).
  - This is empirical evidence for those three repositories and one embedding model, **not** a guarantee of identical rankings for every embedding model, dimension, or dataset. Callers requiring full `float64` precision can call `SetVectorDType("float64")`.

---

## 2. Read-Only Investigation — External `behavior` Retrieval Misses

No chunker, ranking, or fusion code was changed. Below is the source-verified diagnosis of all 6 external `behavior` queries from Phase 4.3 (`docs/evaluation.md`, `hybrid_full float64` scored `R@1=0.000`, `R@3=0.250`, `R@5=0.417`, `MRR=0.186`):

| Query | Expected | `semantic` R@1 / R@5 | `lexical` R@1 / R@5 | `hybrid_full` R@1 / R@5 | Concrete Evidence & Root Cause(s) |
| :--- | :--- | :---: | :---: | :---: | :--- |
| **`mux-04`**<br>URL path/host/query var extraction | `regexp.go::setMatch`,<br>`regexp.go::extractVars` | **0.50** / 0.50 | 0.00 / 0.00 | 0.00 / 0.50 | **Missing doc comment + RRF dilution.** `setMatch` has `// setMatch extracts the variables from the URL once a route matches.` (stripped during chunking). Semantic *already* ranked `setMatch` #1; lexical promoted `getURLQuery` (#2) ahead of it in RRF. `extractVars` has no doc comment and short generic tokens. |
| **`mux-05`**<br>router dispatch to handler or 404/405 | `mux.go::ServeHTTP`,<br>`mux.go::Match` | 0.00 / 0.50 | 0.00 / 0.50 | 0.00 / 0.50 | **Struct-beats-method + missing doc comment.** `mux.go::Router` took **#1 across all 4 modes** (struct name matches query noun plus `NotFoundHandler` / `MethodNotAllowedHandler` fields). `ServeHTTP`'s doc comment (`// ServeHTTP dispatches the handler registered in the matched route.`) is stripped. |
| **`mux-06`**<br>reverse URL from key-value pairs | `route.go::URL` | 0.00 / 0.00 | **1.00** / 1.00 | 0.00 / 1.00 | **Exact identifier shadowed by semantic helper.** Lexical nailed `route.go::URL` at **#1**, while semantic ranked unexported `regexp.go::url` #1 and omitted `route.go::URL` from top-5 (`route.go::URL`'s doc comment is stripped). Equal-weight RRF placed `regexp.go::url` and `routeRegexp` ahead. |
| **`zap-04`**<br>rate-limit repeated entries per tick w/ counters | `zapcore/sampler.go::IncCheckReset`,<br>`zapcore/sampler.go::Check` | 0.00 / 0.00 | 0.00 / 0.50 | 0.00 / 0.00 | **Struct-beats-method + vocabulary mismatch.** `zapcore/sampler.go::counter` struct took **#1 across all 4 modes** (name matches "counters"). Neither method body contains "rate-limit" or "repeated". Lexical found `IncCheckReset` at #4, but semantic displaced it with `LoggedEntry`, `ObservedLogs`, and `benchmarkRow`. |
| **`zap-05`**<br>register sink URLs by scheme & open paths | `sink.go::RegisterSink`,<br>`sink.go::newSink` | 0.00 / 0.50 | 0.00 / **1.00** | 0.00 / 0.50 | **Multi-target + RRF dilution.** Lexical put **both** `newSink` (#3) and `RegisterSink` (#4) in top-5, and semantic put `RegisterSink` #2 — yet RRF promoted `config.go::openSinks`, `sinkRegistry`, and `newFileSinkFromPath`, pushing `newSink` out of top-5. `RegisterSink`'s scheme doc comment is stripped. |
| **`zap-06`**<br>write logs to multiple cores simultaneously | `zapcore/tee.go::NewTee`,<br>`zapcore/tee.go::Write` | 0.00 / 0.00 | 0.00 / 0.00 | 0.00 / 0.00 | **Missing doc comment + vocabulary mismatch + generic `Write` collision.** `NewTee`'s doc comment explicitly says `// NewTee creates a Core that duplicates log entries into two or more underlying Cores.`, which is stripped. Without it, its short `switch len(cores)` body shares almost no terms with the query, and 5 other `Write` methods fill lexical top-5. |

### Root-Cause Summary (6 external `behavior` queries)
1. **Stripped Go doc comments (5/6):** Go authors put behavioral descriptions in doc comments (`"extracts the variables"`, `"dispatches the handler"`, `"duplicates log entries into two or more underlying Cores"`), which are currently excluded from indexed chunk text.
2. **Short parent struct chunks outranking methods (4/6):** Struct definitions (`Router`, `counter`, `sinkRegistry`, `Logger`, `ioCore`) repeatedly occupy top-1/top-2 ahead of the implementing method.
3. **RRF dilution / generic-name collision (3/6):** Even when semantic (`mux-04`) or lexical (`mux-06`, `zap-05`) hit the right target inside top-5, equal-weight RRF let generic helpers or structs displace it.
4. **Vocabulary mismatch (2/6):** Terms like `"rate-limit"` or `"simultaneously"` do not appear inside the method body tokens.

---

## 3. Accepted Limitations
- `index.lock` is advisory across cooperating CodePilot processes; external readers bypassing `LockRepository` could race with vector generation garbage collection.
- Deferred rollback and vector temp-file cleanup call `os.Remove` directly (bypassing `ops.remove` fault-injection hooks).
- `decodeVectorFile` buffers the raw sidecar bytes before decoding into `[]float64`.
- `MinSemanticScore` is opt-in and model/corpus-dependent; `codepilot` self-eval exhibits positive/negative semantic score overlap.
- `float32` default evidence covers 3 Go repos and 1 embedding model (`qwen3-embedding:latest`); callers needing `float64` precision must call `SetVectorDType("float64")`.
- The Phase 4.3 dataset remains frozen; no re-tuning was performed against it.

---

## 4. Deferred Improvements (Phase 4.5 / Future)
- Evaluate **doc-comment inclusion** in `CodeChunker` (requires separate approval since chunker syntax was frozen in G3.3, plus fresh non-frozen evaluation queries).
- Evaluate **struct-vs-method ranking behavior** after doc comments are studied.
- Optional live re-run of `qwen3:8b` agent tasks with `-no-think` / higher timeouts to measure agent reasoning/abstention separately from execution timeouts.
- Final documentation/release polish and upgrading GitHub Actions (`actions/checkout`, `actions/setup-node`, `actions/setup-go`) to clear the non-blocking Node.js 20 deprecation warnings (Phase 4.5).
