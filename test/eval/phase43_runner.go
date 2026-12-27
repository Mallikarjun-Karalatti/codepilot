//go:build ignore

// Phase 4.3 real-world retrieval and agent evaluation runner.
//
// Usage:
//
//	go run test/eval/phase43_runner.go -mode=validate -codepilot-root=. -repos-dir=<dir>
//	go run test/eval/phase43_runner.go -mode=embed    -codepilot-root=. -repos-dir=<dir> -index-dir=<dir>
//	go run test/eval/phase43_runner.go -mode=eval     -codepilot-root=. -repos-dir=<dir> -index-dir=<dir> -out-dir=<dir>
//	go run test/eval/phase43_runner.go -mode=agent    -codepilot-root=. -repos-dir=<dir> -index-dir=<dir> -out-dir=<dir>
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

type datasetFile struct {
	DatasetVersion string        `json:"dataset_version"`
	EmbeddingModel string        `json:"embedding_model"`
	EmbeddingDim   int           `json:"embedding_dim"`
	AgentModel     string        `json:"agent_model"`
	Repositories   []datasetRepo `json:"repositories"`
}

type datasetRepo struct {
	ID                  string         `json:"id"`
	Tier                string         `json:"tier"`
	SelfEvaluation      bool           `json:"self_evaluation"`
	URL                 string         `json:"url"`
	License             string         `json:"license"`
	CommitSHA           string         `json:"commit_sha"`
	ExcludedDirectories []string       `json:"excluded_directories"`
	IncludeTests        bool           `json:"include_tests"`
	ExpectedFiles       int            `json:"expected_files"`
	ExpectedChunks      int            `json:"expected_chunks"`
	Queries             []datasetQuery `json:"queries"`
}

type expectedRef struct {
	SourceFile string `json:"source_file"`
	Name       string `json:"name"`
}

type datasetQuery struct {
	ID        string        `json:"id"`
	Category  string        `json:"category"`
	Question  string        `json:"question"`
	Expected  []expectedRef `json:"expected"`
	AgentTask bool          `json:"agent_task"`
}

type cachingEmbedder struct {
	inner *agent.EmbeddingClient
	mu    sync.Mutex
	cache map[string][]float64
	calls int
}

func (c *cachingEmbedder) Embed(text string) ([]float64, error) {
	c.mu.Lock()
	if v, ok := c.cache[text]; ok {
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	v, err := c.inner.Embed(text)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.cache[text] = v
	c.calls++
	c.mu.Unlock()
	return v, nil
}

type noopEmbedder struct{ dim int }

func (n noopEmbedder) Embed(string) ([]float64, error) {
	v := make([]float64, n.dim)
	if len(v) > 0 {
		v[0] = 1
	}
	return v, nil
}

func normPath(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	return p
}

func repoRoot(r datasetRepo, codepilotRoot, reposDir string) string {
	if r.ID == "codepilot" {
		return codepilotRoot
	}
	return filepath.Join(reposDir, r.ID)
}

func indexConfigFor(r datasetRepo, dim int) indexer.IndexConfig {
	cfg := indexer.DefaultIndexConfig()
	cfg.EmbeddingDimension = dim
	cfg.ExcludedDirectories = append([]string(nil), r.ExcludedDirectories...)
	cfg.IncludeTests = r.IncludeTests
	return cfg
}

func totalDiskBytes(repoDir string) (total, meta, vec int64) {
	if fi, err := os.Stat(filepath.Join(repoDir, "index.json")); err == nil {
		meta = fi.Size()
		total += fi.Size()
	}
	matches, _ := filepath.Glob(filepath.Join(repoDir, "vectors.*.bin"))
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil {
			vec += fi.Size()
			total += fi.Size()
		}
	}
	return total, meta, vec
}

func quantizeF32(docs []indexer.CodeDocument) []indexer.CodeDocument {
	out := make([]indexer.CodeDocument, len(docs))
	for i, d := range docs {
		emb := make([]float64, len(d.Embedding))
		for j, v := range d.Embedding {
			emb[j] = float64(float32(v))
		}
		out[i] = indexer.CodeDocument{Chunk: d.Chunk, Embedding: emb}
	}
	return out
}

type modeSummary struct {
	Mode              string                     `json:"mode"`
	DType             string                     `json:"dtype"`
	MatchMode         string                     `json:"match_mode"`
	PositiveQueries   int                        `json:"positive_queries"`
	NegativeQueries   int                        `json:"negative_queries"`
	RecallAt1         float64                    `json:"recall_at_1"`
	RecallAt3         float64                    `json:"recall_at_3"`
	RecallAt5         float64                    `json:"recall_at_5"`
	MRR               float64                    `json:"mrr"`
	NegAvgTopScore    float64                    `json:"neg_avg_top_score"`
	NegNonEmptyRate   float64                    `json:"neg_non_empty_rate"`
	MeanWarmLatencyUS float64                    `json:"mean_warm_latency_us"`
	ByCategory        map[string]categorySummary `json:"by_category"`
}

type categorySummary struct {
	Count     int     `json:"count"`
	RecallAt1 float64 `json:"recall_at_1"`
	RecallAt3 float64 `json:"recall_at_3"`
	RecallAt5 float64 `json:"recall_at_5"`
	MRR       float64 `json:"mrr"`
}

type queryEvalRow struct {
	QueryID  string   `json:"query_id"`
	Category string   `json:"category"`
	Mode     string   `json:"mode"`
	DType    string   `json:"dtype"`
	Top5     []string `json:"top5"`
	TopScore float64  `json:"top_score"`
	R1       float64  `json:"r1"`
	R3       float64  `json:"r3"`
	R5       float64  `json:"r5"`
	MRR      float64  `json:"mrr"`
}

type embedRecord struct {
	RepoID     string `json:"repo_id"`
	Files      int    `json:"files"`
	Chunks     int    `json:"chunks"`
	ParseMS    int64  `json:"parse_ms"`
	EmbedMS    int64  `json:"embed_ms"`
	PersistMS  int64  `json:"persist_ms"`
	TotalMS    int64  `json:"total_ms"`
	TotalBytes int64  `json:"total_bytes"`
	MetaBytes  int64  `json:"meta_bytes"`
	VecBytes   int64  `json:"vec_bytes"`
	SchemaVer  int    `json:"schema_version"`
	VecDType   string `json:"vector_dtype"`
	Timestamp  string `json:"timestamp"`
}

type candidateHit struct {
	File  string
	Name  string
	Score float64
}

func scoreHits(q datasetQuery, hits []candidateHit, nameOnly bool) (r1, r3, r5, mrr float64) {
	keyOf := func(file, name string) string {
		if nameOnly {
			return name
		}
		return normPath(file) + "::" + name
	}
	expected := make(map[string]struct{}, len(q.Expected))
	for _, e := range q.Expected {
		expected[keyOf(e.SourceFile, e.Name)] = struct{}{}
	}
	if len(expected) == 0 {
		return 0, 0, 0, 0
	}
	recallAt := func(k int) float64 {
		lim := k
		if len(hits) < lim {
			lim = len(hits)
		}
		found := 0
		seen := make(map[string]bool, lim)
		for i := 0; i < lim; i++ {
			key := keyOf(hits[i].File, hits[i].Name)
			if seen[key] {
				continue
			}
			seen[key] = true
			if _, ok := expected[key]; ok {
				found++
			}
		}
		return float64(found) / float64(len(expected))
	}
	firstRank := 0
	for i, h := range hits {
		if _, ok := expected[keyOf(h.File, h.Name)]; ok {
			firstRank = i + 1
			break
		}
	}
	if firstRank > 0 {
		mrr = 1.0 / float64(firstRank)
	}
	return recallAt(1), recallAt(3), recallAt(5), mrr
}

func aggregateRows(mode, dtype, matchMode string, queries []datasetQuery, allHits [][]candidateHit, latencies []time.Duration) (modeSummary, []queryEvalRow) {
	s := modeSummary{
		Mode:       mode,
		DType:      dtype,
		MatchMode:  matchMode,
		ByCategory: map[string]categorySummary{},
	}
	type catAcc struct {
		n             int
		r1, r3, r5, m float64
	}
	cats := map[string]*catAcc{}
	var sumR1, sumR3, sumR5, sumMRR, sumNegScore float64
	var negNonEmpty int
	var sumLatUS float64
	rows := make([]queryEvalRow, 0, len(queries))

	for i, q := range queries {
		hits := allHits[i]
		sumLatUS += float64(latencies[i].Microseconds())
		top5 := make([]string, 0, len(hits))
		for _, h := range hits {
			top5 = append(top5, normPath(h.File)+"::"+h.Name)
		}
		topScore := 0.0
		if len(hits) > 0 {
			topScore = hits[0].Score
		}
		if len(q.Expected) == 0 {
			s.NegativeQueries++
			sumNegScore += topScore
			if len(hits) > 0 && topScore > 0 {
				negNonEmpty++
			}
			rows = append(rows, queryEvalRow{QueryID: q.ID, Category: q.Category, Mode: mode, DType: dtype, Top5: top5, TopScore: topScore})
			continue
		}
		r1, r3, r5, mrr := scoreHits(q, hits, matchMode == "name_only")
		s.PositiveQueries++
		sumR1 += r1
		sumR3 += r3
		sumR5 += r5
		sumMRR += mrr
		acc := cats[q.Category]
		if acc == nil {
			acc = &catAcc{}
			cats[q.Category] = acc
		}
		acc.n++
		acc.r1 += r1
		acc.r3 += r3
		acc.r5 += r5
		acc.m += mrr
		rows = append(rows, queryEvalRow{QueryID: q.ID, Category: q.Category, Mode: mode, DType: dtype, Top5: top5, TopScore: topScore, R1: r1, R3: r3, R5: r5, MRR: mrr})
	}

	if s.PositiveQueries > 0 {
		n := float64(s.PositiveQueries)
		s.RecallAt1 = sumR1 / n
		s.RecallAt3 = sumR3 / n
		s.RecallAt5 = sumR5 / n
		s.MRR = sumMRR / n
	}
	if s.NegativeQueries > 0 {
		s.NegAvgTopScore = sumNegScore / float64(s.NegativeQueries)
		s.NegNonEmptyRate = float64(negNonEmpty) / float64(s.NegativeQueries)
	}
	if len(queries) > 0 {
		s.MeanWarmLatencyUS = sumLatUS / float64(len(queries))
	}
	for k, a := range cats {
		s.ByCategory[k] = categorySummary{
			Count:     a.n,
			RecallAt1: a.r1 / float64(a.n),
			RecallAt3: a.r3 / float64(a.n),
			RecallAt5: a.r5 / float64(a.n),
			MRR:       a.m / float64(a.n),
		}
	}
	return s, rows
}

func validateDataset(ds datasetFile, codepilotRoot, reposDir string) error {
	for _, r := range ds.Repositories {
		root := repoRoot(r, codepilotRoot, reposDir)
		tmpStore, err := os.MkdirTemp("", "p43val-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpStore)
		store, err := indexer.NewFilesystemIndexStore(tmpStore)
		if err != nil {
			return err
		}
		idx := &indexer.IncrementalIndexer{Config: indexConfigFor(r, 4), Embedder: noopEmbedder{dim: 4}, Store: store}
		state, err := idx.Index(context.Background(), root)
		if err != nil {
			return fmt.Errorf("index %s: %w", r.ID, err)
		}
		present := map[string]bool{}
		for _, c := range state.Chunks {
			present[normPath(c.SourceFile)+"::"+c.Name] = true
		}
		missing := 0
		for _, q := range r.Queries {
			for _, e := range q.Expected {
				key := normPath(e.SourceFile) + "::" + e.Name
				if !present[key] {
					fmt.Printf("MISSING [%s/%s] %s\n", r.ID, q.ID, key)
					missing++
				}
			}
		}
		fmt.Printf("VALIDATED %-10s files=%2d (want %2d) chunks=%3d (want %3d) queries=%2d missing_refs=%d\n",
			r.ID, state.Stats.FilesScanned, r.ExpectedFiles, len(state.Chunks), r.ExpectedChunks, len(r.Queries), missing)
		if missing > 0 {
			return fmt.Errorf("%s has %d missing ground-truth references", r.ID, missing)
		}
	}
	return nil
}

func main() {
	mode := flag.String("mode", "validate", "validate | embed | eval | agent")
	datasetPath := flag.String("dataset", "test/eval/phase43_dataset.json", "path to frozen dataset JSON")
	codepilotRoot := flag.String("codepilot-root", ".", "path to CodePilot repo root")
	reposDir := flag.String("repos-dir", "", "directory containing cloned mux and zap repos")
	indexDir := flag.String("index-dir", "", "external directory for cached v2 indexes and query embeddings")
	outDir := flag.String("out-dir", "", "directory for JSON result artifacts")
	ollamaURL := flag.String("ollama-url", "http://localhost:11434", "Ollama base URL")
	onlyRepo := flag.String("repo", "", "optional single repository id filter for embed/agent")
	flag.Parse()

	rawDS, err := os.ReadFile(*datasetPath)
	if err != nil {
		panic(err)
	}
	var ds datasetFile
	if err := json.Unmarshal(rawDS, &ds); err != nil {
		panic(err)
	}

	ctx := context.Background()

	switch *mode {
	case "validate":
		if err := validateDataset(ds, *codepilotRoot, *reposDir); err != nil {
			fmt.Fprintf(os.Stderr, "validation failed: %v\n", err)
			os.Exit(1)
		}

	case "embed":
		if *indexDir == "" || *outDir == "" {
			panic("-index-dir and -out-dir are required")
		}
		if err := os.MkdirAll(*indexDir, 0o700); err != nil {
			panic(err)
		}
		if err := os.MkdirAll(*outDir, 0o700); err != nil {
			panic(err)
		}
		store, err := indexer.NewFilesystemIndexStore(*indexDir)
		if err != nil {
			panic(err)
		}
		emb := agent.NewEmbeddingClient(*ollamaURL, ds.EmbeddingModel)
		// Slightly shorter per-request check via context happens in client timeout.
		for _, r := range ds.Repositories {
			if *onlyRepo != "" && r.ID != *onlyRepo {
				continue
			}
			root := repoRoot(r, *codepilotRoot, *reposDir)
			cfg := indexConfigFor(r, ds.EmbeddingDim)
			cfg.EmbedWorkers = 1 // Ollama serializes inference locally; avoid queue contention
			idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: emb, Store: store}
			start := time.Now()
			state, err := idx.Index(ctx, root)
			if err != nil {
				panic(fmt.Errorf("embed %s: %w", r.ID, err))
			}
			elapsed := time.Since(start)
			repoID, _ := indexer.CanonicalRepositoryID(root)
			totalB, metaB, vecB := totalDiskBytes(filepath.Join(*indexDir, repoID))
			rec := embedRecord{
				RepoID:     r.ID,
				Files:      state.Stats.FilesScanned,
				Chunks:     len(state.Chunks),
				ParseMS:    state.Metrics.ParseDuration.Milliseconds(),
				EmbedMS:    state.Metrics.EmbedDuration.Milliseconds(),
				PersistMS:  state.Metrics.PersistDuration.Milliseconds(),
				TotalMS:    elapsed.Milliseconds(),
				TotalBytes: totalB,
				MetaBytes:  metaB,
				VecBytes:   vecB,
				SchemaVer:  state.Manifest.SchemaVersion,
				VecDType:   state.Manifest.VectorDType,
				Timestamp:  time.Now().UTC().Format(time.RFC3339),
			}
			rb, _ := json.MarshalIndent(rec, "", "  ")
			_ = os.WriteFile(filepath.Join(*outDir, "embed_"+r.ID+".json"), rb, 0o600)
			fmt.Printf("EMBEDDED %-10s files=%d chunks=%d embed=%dms persist=%dms total=%dms disk=%.2f MiB (meta=%.2f vec=%.2f) schema=v%d dtype=%s\n",
				r.ID, rec.Files, rec.Chunks, rec.EmbedMS, rec.PersistMS, rec.TotalMS,
				float64(rec.TotalBytes)/(1024*1024), float64(rec.MetaBytes)/(1024*1024), float64(rec.VecBytes)/(1024*1024),
				rec.SchemaVer, rec.VecDType)
		}

	case "eval":
		if *indexDir == "" || *outDir == "" {
			panic("-index-dir and -out-dir are required")
		}
		if err := os.MkdirAll(*outDir, 0o700); err != nil {
			panic(err)
		}
		store, err := indexer.NewFilesystemIndexStore(*indexDir)
		if err != nil {
			panic(err)
		}
		qCachePath := filepath.Join(*indexDir, "query_embeddings_cache.json")
		qCache := map[string][]float64{}
		if b, err := os.ReadFile(qCachePath); err == nil {
			_ = json.Unmarshal(b, &qCache)
		}
		emb := &cachingEmbedder{inner: agent.NewEmbeddingClient(*ollamaURL, ds.EmbeddingModel), cache: qCache}
		// Pre-embed all unique query texts once.
		qEmbedStart := time.Now()
		for _, r := range ds.Repositories {
			for _, q := range r.Queries {
				if _, err := emb.Embed(q.Question); err != nil {
					panic(fmt.Errorf("embed query %s: %w", q.ID, err))
				}
			}
		}
		qEmbedElapsed := time.Since(qCacheSave(qCachePath, qCache))
		_ = qEmbedElapsed
		fmt.Printf("Query embeddings cached: %d unique queries (%d new Ollama calls in %v)\n", len(qCache), emb.calls, time.Since(qEmbedStart).Round(time.Millisecond))

		type repoReport struct {
			RepoID          string         `json:"repo_id"`
			Tier            string         `json:"tier"`
			SelfEvaluation  bool           `json:"self_evaluation"`
			CommitSHA       string         `json:"commit_sha"`
			Files           int            `json:"files"`
			Chunks          int            `json:"chunks"`
			DiskBytes       int64          `json:"disk_bytes"`
			MetaBytes       int64          `json:"meta_bytes"`
			VecBytes        int64          `json:"vec_bytes"`
			CosineSelfMax   float64        `json:"cosine_self_max_err"`
			CosinePairMax   float64        `json:"cosine_pair_max_err"`
			RankDiffsHybrid int            `json:"rank_diffs_hybrid_f64_vs_f32"`
			RankDiffsSem    int            `json:"rank_diffs_semantic_f64_vs_f32"`
			Summaries       []modeSummary  `json:"summaries"`
			Queries         []queryEvalRow `json:"queries"`
		}

		var allReports []repoReport
		var extQueries, allQueries []datasetQuery
		extHits := map[string][][]candidateHit{}
		allHits := map[string][][]candidateHit{}
		extLat := map[string][]time.Duration{}
		allLat := map[string][]time.Duration{}

		for _, r := range ds.Repositories {
			root := repoRoot(r, *codepilotRoot, *reposDir)
			repoID, _ := indexer.CanonicalRepositoryID(root)
			idx := &indexer.IncrementalIndexer{Config: indexConfigFor(r, ds.EmbeddingDim), Embedder: emb, Store: store}
			state64, err := idx.Load(ctx, root)
			if err != nil {
				panic(fmt.Errorf("load %s: %w", r.ID, err))
			}
			totalB, metaB, vecB := totalDiskBytes(filepath.Join(*indexDir, repoID))
			docs32 := quantizeF32(state64.Documents)
			state32 := *state64
			state32.Documents = docs32

			var selfMax, pairMax float64
			for i := range state64.Documents {
				c, _ := indexer.CosineSimilarity(state64.Documents[i].Embedding, docs32[i].Embedding)
				if d := math.Abs(1.0 - c); d > selfMax {
					selfMax = d
				}
				for j := i + 1; j < len(state64.Documents); j++ {
					c64, _ := indexer.CosineSimilarity(state64.Documents[i].Embedding, state64.Documents[j].Embedding)
					c32, _ := indexer.CosineSimilarity(docs32[i].Embedding, docs32[j].Embedding)
					if d := math.Abs(c64 - c32); d > pairMax {
						pairMax = d
					}
				}
			}

			irepo64, err := retrieval.NewIndexedRepository(state64, emb)
			if err != nil {
				panic(err)
			}
			irepo32, err := retrieval.NewIndexedRepository(&state32, emb)
			if err != nil {
				panic(err)
			}
			ret64 := irepo64.Retriever()
			ret32 := irepo32.Retriever()

			rr := repoReport{
				RepoID:         r.ID,
				Tier:           r.Tier,
				SelfEvaluation: r.SelfEvaluation,
				CommitSHA:      r.CommitSHA,
				Files:          len(state64.Manifest.Files),
				Chunks:         len(state64.Documents),
				DiskBytes:      totalB,
				MetaBytes:      metaB,
				VecBytes:       vecB,
				CosineSelfMax:  selfMax,
				CosinePairMax:  pairMax,
			}

			runSet := func(modeName, dtype string, irepo *retrieval.IndexedRepository, ret *retrieval.HybridEvidenceRetriever) ([][]candidateHit, []time.Duration) {
				hitsList := make([][]candidateHit, len(r.Queries))
				lats := make([]time.Duration, len(r.Queries))
				for i, q := range r.Queries {
					t0 := time.Now()
					var hits []candidateHit
					switch modeName {
					case "semantic":
						res, err := irepo.Engine.Search(q.Question, 5)
						if err != nil {
							panic(err)
						}
						for _, x := range res {
							hits = append(hits, candidateHit{x.Chunk.SourceFile, x.Chunk.Name, x.Score})
						}
					case "lexical":
						res, err := ret.LexicalScorer.Rank(q.Question, irepo.Chunks, 5)
						if err != nil {
							panic(err)
						}
						for _, x := range res {
							hits = append(hits, candidateHit{x.Chunk.SourceFile, x.Chunk.Name, x.Score})
						}
					case "hybrid_rrf":
						sem, _ := irepo.Engine.Search(q.Question, 5)
						lex, _ := ret.LexicalScorer.Rank(q.Question, irepo.Chunks, 5)
						fused, err := retrieval.ReciprocalRankFusion(sem, lex, 60)
						if err != nil {
							panic(err)
						}
						if len(fused) > 5 {
							fused = fused[:5]
						}
						for _, x := range fused {
							hits = append(hits, candidateHit{x.Chunk.SourceFile, x.Chunk.Name, x.CombinedScore})
						}
					case "hybrid_full":
						res, err := ret.Retrieve(q.Question)
						if err != nil {
							panic(err)
						}
						for _, x := range res {
							hits = append(hits, candidateHit{x.Chunk.SourceFile, x.Chunk.Name, x.Score})
						}
					}
					lats[i] = time.Since(t0)
					hitsList[i] = hits
				}
				return hitsList, lats
			}

			sem64, sem64Lat := runSet("semantic", "float64", irepo64, ret64)
			sem32, sem32Lat := runSet("semantic", "float32", irepo32, ret32)
			lex64, lex64Lat := runSet("lexical", "float64", irepo64, ret64)
			rrf64, rrf64Lat := runSet("hybrid_rrf", "float64", irepo64, ret64)
			hyb64, hyb64Lat := runSet("hybrid_full", "float64", irepo64, ret64)
			hyb32, hyb32Lat := runSet("hybrid_full", "float32", irepo32, ret32)

			countDiffs := func(a, b [][]candidateHit) int {
				diffs := 0
				for i := range a {
					if len(a[i]) != len(b[i]) {
						diffs++
						continue
					}
					for j := range a[i] {
						if normPath(a[i][j].File) != normPath(b[i][j].File) || a[i][j].Name != b[i][j].Name {
							diffs++
							break
						}
					}
				}
				return diffs
			}
			rr.RankDiffsSem = countDiffs(sem64, sem32)
			rr.RankDiffsHybrid = countDiffs(hyb64, hyb32)

			combos := []struct {
				mode, dtype, match string
				hits               [][]candidateHit
				lat                []time.Duration
				storeAgg           bool
			}{
				{"semantic", "float64", "file_and_name", sem64, sem64Lat, true},
				{"semantic", "float32", "file_and_name", sem32, sem32Lat, true},
				{"lexical", "float64", "file_and_name", lex64, lex64Lat, true},
				{"hybrid_rrf", "float64", "file_and_name", rrf64, rrf64Lat, true},
				{"hybrid_full", "float64", "file_and_name", hyb64, hyb64Lat, true},
				{"hybrid_full", "float32", "file_and_name", hyb32, hyb32Lat, true},
				{"hybrid_full", "float64", "name_only", hyb64, hyb64Lat, false},
			}
			for _, c := range combos {
				sum, rows := aggregateRows(c.mode, c.dtype, c.match, r.Queries, c.hits, c.lat)
				rr.Summaries = append(rr.Summaries, sum)
				if c.match == "file_and_name" {
					rr.Queries = append(rr.Queries, rows...)
				}
				if c.storeAgg {
					key := c.mode + "|" + c.dtype
					allHits[key] = append(allHits[key], c.hits...)
					allLat[key] = append(allLat[key], c.lat...)
					if !r.SelfEvaluation {
						extHits[key] = append(extHits[key], c.hits...)
						extLat[key] = append(extLat[key], c.lat...)
					}
				}
			}
			allQueries = append(allQueries, r.Queries...)
			if !r.SelfEvaluation {
				extQueries = append(extQueries, r.Queries...)
			}
			allReports = append(allReports, rr)

			fmt.Printf("\n=== REPO: %s (tier=%s, self_eval=%v, files=%d, chunks=%d, disk=%.2f MiB) ===\n",
				r.ID, r.Tier, r.SelfEvaluation, rr.Files, rr.Chunks, float64(rr.DiskBytes)/(1024*1024))
			fmt.Printf("float32 drift: max|1-cos(v64,v32)|=%.3e max|cos64-cos32|=%.3e rankDiffs(sem=%d, hybrid=%d)\n",
				rr.CosineSelfMax, rr.CosinePairMax, rr.RankDiffsSem, rr.RankDiffsHybrid)
			for _, s := range rr.Summaries {
				fmt.Printf("  %-12s %-7s %-13s R@1=%.3f R@3=%.3f R@5=%.3f MRR=%.3f NegAvg=%.4f Neg>0=%.0f%% Warm=%.0fus\n",
					s.Mode, s.DType, s.MatchMode, s.RecallAt1, s.RecallAt3, s.RecallAt5, s.MRR, s.NegAvgTopScore, s.NegNonEmptyRate*100, s.MeanWarmLatencyUS)
			}
		}

		// Print external-only and all-3 aggregates.
		var extAgg, allAgg []modeSummary
		keys := []string{"semantic|float64", "semantic|float32", "lexical|float64", "hybrid_rrf|float64", "hybrid_full|float64", "hybrid_full|float32"}
		fmt.Printf("\n=== AGGREGATE: EXTERNAL ONLY (mux + zap, %d queries) ===\n", len(extQueries))
		for _, k := range keys {
			parts := strings.Split(k, "|")
			s, _ := aggregateRows(parts[0], parts[1], "file_and_name", extQueries, extHits[k], extLat[k])
			extAgg = append(extAgg, s)
			fmt.Printf("  %-12s %-7s R@1=%.3f R@3=%.3f R@5=%.3f MRR=%.3f NegAvg=%.4f Neg>0=%.0f%% Warm=%.0fus\n",
				s.Mode, s.DType, s.RecallAt1, s.RecallAt3, s.RecallAt5, s.MRR, s.NegAvgTopScore, s.NegNonEmptyRate*100, s.MeanWarmLatencyUS)
		}
		fmt.Printf("\n=== AGGREGATE: ALL 3 REPOS (mux + codepilot + zap, %d queries) ===\n", len(allQueries))
		for _, k := range keys {
			parts := strings.Split(k, "|")
			s, _ := aggregateRows(parts[0], parts[1], "file_and_name", allQueries, allHits[k], allLat[k])
			allAgg = append(allAgg, s)
			fmt.Printf("  %-12s %-7s R@1=%.3f R@3=%.3f R@5=%.3f MRR=%.3f NegAvg=%.4f Neg>0=%.0f%% Warm=%.0fus\n",
				s.Mode, s.DType, s.RecallAt1, s.RecallAt3, s.RecallAt5, s.MRR, s.NegAvgTopScore, s.NegNonEmptyRate*100, s.MeanWarmLatencyUS)
		}

		// Category breakdown for hybrid_full float64 external vs all.
		extHyb, _ := aggregateRows("hybrid_full", "float64", "file_and_name", extQueries, extHits["hybrid_full|float64"], extLat["hybrid_full|float64"])
		catNames := make([]string, 0, len(extHyb.ByCategory))
		for c := range extHyb.ByCategory {
			catNames = append(catNames, c)
		}
		sort.Strings(catNames)
		fmt.Println("\n=== CATEGORY BREAKDOWN (hybrid_full float64, external only) ===")
		for _, c := range catNames {
			m := extHyb.ByCategory[c]
			fmt.Printf("  %-15s (n=%2d): R@1=%.3f R@3=%.3f R@5=%.3f MRR=%.3f\n", c, m.Count, m.RecallAt1, m.RecallAt3, m.RecallAt5, m.MRR)
		}

		out := map[string]any{
			"dataset_version": ds.DatasetVersion,
			"embedding_model": ds.EmbeddingModel,
			"embedding_dim":   ds.EmbeddingDim,
			"reports":         allReports,
			"external_agg":    extAgg,
			"all_agg":         allAgg,
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		_ = os.WriteFile(filepath.Join(*outDir, "retrieval_results.json"), b, 0o600)

	case "agent":
		if *indexDir == "" || *outDir == "" {
			panic("-index-dir and -out-dir are required")
		}
		if err := os.MkdirAll(*outDir, 0o700); err != nil {
			panic(err)
		}
		store, err := indexer.NewFilesystemIndexStore(*indexDir)
		if err != nil {
			panic(err)
		}
		qCachePath := filepath.Join(*indexDir, "query_embeddings_cache.json")
		qCache := map[string][]float64{}
		if b, err := os.ReadFile(qCachePath); err == nil {
			_ = json.Unmarshal(b, &qCache)
		}
		emb := &cachingEmbedder{inner: agent.NewEmbeddingClient(*ollamaURL, ds.EmbeddingModel), cache: qCache}
		llm := agent.NewLLMClient(*ollamaURL, ds.AgentModel)

		type agentRecord struct {
			RepoID    string            `json:"repo_id"`
			QueryID   string            `json:"query_id"`
			Category  string            `json:"category"`
			Question  string            `json:"question"`
			Expected  []expectedRef     `json:"expected"`
			Completed bool              `json:"completed"`
			Steps     int               `json:"steps"`
			ToolsUsed []string          `json:"tools_used"`
			ElapsedMS int64             `json:"elapsed_ms"`
			Error     string            `json:"error,omitempty"`
			Answer    string            `json:"answer"`
			Trace     []agent.AgentStep `json:"trace"`
		}
		var records []agentRecord
		for _, r := range ds.Repositories {
			if *onlyRepo != "" && r.ID != *onlyRepo {
				continue
			}
			root := repoRoot(r, *codepilotRoot, *reposDir)
			idx := &indexer.IncrementalIndexer{Config: indexConfigFor(r, ds.EmbeddingDim), Embedder: emb, Store: store}
			state, err := idx.Load(ctx, root)
			if err != nil {
				panic(err)
			}
			irepo, err := retrieval.NewIndexedRepository(state, emb)
			if err != nil {
				panic(err)
			}
			tools := agent.NewCodePilotTools(irepo)
			ag := agent.NewCodePilotAgent(tools, llm)

			for _, q := range r.Queries {
				if !q.AgentTask {
					continue
				}
				t0 := time.Now()
				res, err := ag.Run(ctx, q.Question)
				rec := agentRecord{
					RepoID:    r.ID,
					QueryID:   q.ID,
					Category:  q.Category,
					Question:  q.Question,
					Expected:  q.Expected,
					ElapsedMS: time.Since(t0).Milliseconds(),
				}
				if err != nil {
					rec.Error = err.Error()
				}
				if res != nil {
					rec.Completed = res.Completed
					rec.Steps = len(res.Steps)
					rec.Answer = res.Answer
					rec.Trace = res.Steps
					for _, st := range res.Steps {
						if st.ToolName != "" {
							rec.ToolsUsed = append(rec.ToolsUsed, st.ToolName)
						}
					}
				}
				records = append(records, rec)
				fmt.Printf("AGENT %-7s %-14s completed=%v steps=%d tools=%v elapsed=%dms err=%q\n",
					q.ID, q.Category, rec.Completed, rec.Steps, rec.ToolsUsed, rec.ElapsedMS, rec.Error)
			}
		}
		_ = qCacheSave(qCachePath, qCache)
		b, _ := json.MarshalIndent(records, "", "  ")
		outName := "agent_results.json"
		if *onlyRepo != "" {
			outName = "agent_" + *onlyRepo + ".json"
		}
		_ = os.WriteFile(filepath.Join(*outDir, outName), b, 0o600)

	default:
		panic("unknown mode: " + *mode)
	}
}

func qCacheSave(path string, cache map[string][]float64) time.Time {
	b, _ := json.Marshal(cache)
	_ = os.WriteFile(path, b, 0o600)
	return time.Now()
}
