# Security Boundaries & Known Limitations

This document records CodePilot's enforced security boundaries and honest limitations after Gate 1, Gate 2, and Gate 3.

---

## HTTP Browser Security & Local-Only Operation
- Both `codepilot-server` and `codepilot ui` bind to **`127.0.0.1`** by default.
- `browserSecurityMiddleware` validates the `Host` header (DNS-rebinding mitigation) and `Origin` header when present (CSRF mitigation), matching the configured listener host and port. No permissive CORS headers are emitted.
- `POST /api/agent` and `POST /api/tool` require `Content-Type: application/json`, enforce a `1 MiB` body limit, disallow unknown JSON fields, and reject trailing JSON data.
- **No authentication** is implemented. CodePilot is designed for **local single-user operation only**.
- Explicit operator opt-in to non-loopback or wildcard binding (`--host 0.0.0.0` / `::`) exposes source-disclosing and state-changing APIs without authentication and is **not safe on untrusted networks**.

## Filesystem Confinement & Symlinks
- `RepositoryScanner.Scan`, `readFileSnapshotInRoot` (default SHA-256 and `BytesHasher` paths), and `CodePilotTools.ReadFile` all confine file access through **`os.OpenRoot`**.
- **In-repository symlinks** resolving inside the repository root are allowed and indexed using target metadata.
- **Escaping symlinks** resolving outside the repository root are excluded by `Scan` and independently rejected with an error by `readFileSnapshotInRoot` / `ReadFile` if swapped after scanning (no `EvalSymlinks`-then-`os.Open` TOCTOU window).
- **Non-regular files** (directories, FIFOs, devices, sockets) are rejected via `Stat` **before** `open(2)` (and re-verified via `file.Stat()` on the opened descriptor) so reading a FIFO cannot block.
- `ReadFile` enforces an unconditional manifest allowlist (empty manifest authorizes zero files), sensitive-path filtering (`isSensitiveRepoPath`), and output/file/line size limits (`512 KiB` file, `500` lines, `64 KiB` output, `1 MiB` line).
- **Known limitations:**
  - A legacy custom `FileHasher` (without `BytesHasher`) still receives `fullPath` in `HashFile(ctx, fullPath)` and cannot guarantee the same `os.OpenRoot` confinement or single-read snapshot consistency as the default/`BytesHasher` paths.
  - `isPathEscapeError` in `internal/indexer/scanner.go` classifies `os.Root.Stat` escape failures using Go's unexported `"escapes from parent"` error text.
  - `readFileSnapshot` has no hard maximum byte cap when reading large valid `.go` files during indexing.
  - Without file locking on source files, same-size/same-timestamp overwrites occurring within a single filesystem timestamp tick can evade `readFileSnapshot`'s before/after `(Size, ModTime)` check.

## MCP Security & Protocol Limitations
- Stdio framing bounds both message accumulation (`1 MiB`) and oversized-line discard (`1 MiB`), terminating the transport when an oversized line has no newline.
- Context cancellation cannot forcibly interrupt a blocking `os.Stdin` read.
- Repository-root errors are sanitized before returning over MCP.
- Validated via a **real compiled `codepilot-server -mcp` subprocess and protocol-level stdio client** in G3.5; **not** externally validated with `@modelcontextprotocol/inspector`.

## Agent & Prompt-Injection Hardening
- Untrusted tool outputs and code context are wrapped in `<untrusted_tool_output>` / `<untrusted_code_context>` delimiters with case- and whitespace-insensitive closing-tag escaping.
- `parseAgentResponse` ignores `Action:` and `Final Answer:` markers inside triple-backtick fenced code blocks.
- Agent runs are bounded by `defaultAgentMaxSteps = 6` (`maxAgentStepsLimit = 12`), `maxAgentGoalBytes = 4096`, `maxObservationBytes = 32 KiB`, and configurable `MaxRunDuration` (default `2m`, capped at `30m`; caller `ctx` deadline takes precedence). Partial `AgentResult` traces are preserved on post-validation errors and timeouts (`Completed: false`).
- `LLMClient.Think *bool` omits Ollama's `"think"` field when `nil` (never silently disables thinking for other models/providers); explicit `-no-think`, `-llm-timeout`, and `-agent-timeout` flags are exposed on `ask` and `agent` CLI subcommands.
- **Limitation:** These measures harden specific delimiter and parser weaknesses; they do **not** solve prompt injection against untrusted repository content.

## Index Persistence & Recovery
- `FilesystemIndexStore` writes schema v2 (`index.json` metadata + immutable `vectors.<32-hex>.bin` sidecars, `float32` default / `float64` selectable via `SetVectorDType`). It still loads legacy v1 `index.json` files and migrates v1 → v2 without re-embedding.
- Two-phase atomic commit: writes/syncs/closes/renames/syncDirs the vector sidecar, then writes/syncs/closes/renames/syncDirs `index.json` as the commit point. Protected by an in-process mutex and cross-process advisory `index.lock` held across both `Load` and `Commit`/GC.
- Vector sidecar loading validates exact 32-char lowercase hex generation names, overflow-safe dimension/count/file-size bounds (`65536` dim, `1_000_000` count, `2 GiB`), `os.OpenRoot` + `rootFS.Lstat` + `os.SameFile` (rejecting both in-root and out-of-root symlinks), trailing EOF, full-file SHA-256, magic/version/dtype/reserved bytes, and finite floats. `float32` encoding rejects finite `float64` values that overflow `float32`.
- `IncrementalIndexer.Load()` is strictly read-only and fails closed on:
  - `ErrCorruptedIndex` (invalid JSON, empty/`null` payload, unsupported `SchemaVersion`, stray metadata on empty v2 indexes, dangling/duplicate chunk IDs, wrong embedding dimension, checksum/header mismatch, or `NaN`/`Inf` floats).
  - `ErrIndexConfigMismatch` (manifest `IndexConfigFingerprint` does not match current `IndexConfig`).
- Failed commits and failed full reindexes leave the previously valid generation intact. Post-manifest-rename `syncDir` failures return an error honestly without removing the referenced vector file.
- Stale orphaned `index.json.*.tmp` / `vectors.*.tmp` regular files older than `DefaultStaleTempAge` (`1h`) and unreferenced `vectors.<32-hex>.bin` regular files are cleaned up best-effort after a successful commit (using `os.Lstat`).
- **Known persistence limitations:** `index.lock` is advisory across cooperating CodePilot processes (external readers bypassing `LockRepository` could race with generation GC); deferred rollback and temp cleanup call `os.Remove` directly (bypassing `ops.remove` hooks); `decodeVectorFile` buffers the raw sidecar before decoding into `[]float64`; `float32` default evidence covers 3 Go repos / 1 embedding model (`qwen3-embedding:latest`), not every possible model or dataset.
- In-memory metrics reset on restart (`RuntimeMetrics` retains up to `1024` latency samples per category). Percentile thresholds (`1` / `20` / `100`) govern availability only, not statistical stability.

## Go Parsing & Chunker Limitations
- Extracts only top-level `struct`, `function`, and `method` declarations.
- **Not extracted:** `interface` declarations, type aliases / non-struct defined types, package-level `const`/`var` blocks, `import` blocks, and comments (`parser.ParseFile` uses mode `0`).
- **Build tags:** ignored during parsing; conflicting OS/arch declarations in the same directory are both indexed.
- **Nested declarations:** anonymous structs, closures, and function-local `type` declarations remain inside their enclosing function/method chunk.
- **`//line` directives:** `StartLine`/`EndLine` reflect `fset.Position(...).Line`, which honors `//line` directives and may differ from physical file lines.
- **Empty files:** a valid `package foo` file with zero declarations succeeds (tracked with `0` chunks); a truly empty `0`-byte `.go` file fails parsing and preserves the previous valid index.
- **Non-struct receiver methods** (e.g., `type MyInt int; func (m MyInt) String() string`): standalone `CodeChunker.Chunk()` returns an error (`parent struct not found`), while directory-mode `IncrementalIndexer.Index()` succeeds with `ParentID = 0`.
- **Single malformed `.go` file:** fails the entire `Index()` run without committing (previous valid index is preserved).

## Dependencies & CI Status
- Go backend has zero external dependencies (`go.mod` lists `go 1.26.4` only).
- Frontend advisories previously reported in `web/package-lock.json` (`vite` `6.4.3` critical/moderate/low/high, `semver` `6.3.1` moderate) were patched in commit **`ff38441`** (`vite` → `6.4.6`, `semver` → `6.3.2`). `npm audit` now reports **`0` vulnerabilities**.
- Observability console note: `/api/retrieve` returns `combinedScore` (actual fused RRF score) with `semanticScore: null` and `lexicalScore: null` (independent per-modality scores are not exposed by `SearchCode`), and the **Traces** tab currently displays static `mockTraces` from `web/src/mockData.ts` (there is no live trace API endpoint).
- GitHub Actions workflow ([.github/workflows/ci.yml](../.github/workflows/ci.yml)) runs with minimal `contents: read` permissions on `main` pushes and pull requests; verified green across PR #1–#5 and updated to Node 24-native action versions (`actions/checkout@v5`, `actions/setup-go@v6`, `actions/setup-node@v5`).
- `HybridEvidenceRetriever.MinSemanticScore` is opt-in (`0` disabled) and model/corpus-dependent; `codepilot` self-eval exhibits positive/negative semantic score overlap (see [docs/phase44-report.md](phase44-report.md)).
- No environment variables currently override Ollama URL (`http://localhost:11434`) or model names (`qwen3-embedding`, `qwen3:8b`).
