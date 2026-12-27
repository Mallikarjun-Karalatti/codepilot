package retrieval

import (
	"math"
	"testing"
)

type fixedVecEmbedder struct{ vec []float64 }

func (f fixedVecEmbedder) Embed(string) ([]float64, error) { return f.vec, nil }

func newAbstentionTestRetriever(docs []CodeDocument, queryVec []float64, minScore float64) *HybridEvidenceRetriever {
	chunks := make([]CodeChunk, len(docs))
	for i, d := range docs {
		chunks[i] = d.Chunk
	}
	return &HybridEvidenceRetriever{
		SemanticSearch:   &CodeSearchEngine{Embedder: fixedVecEmbedder{vec: queryVec}, Documents: docs},
		LexicalScorer:    &LexicalScorer{Tokenizer: CodeAwareTokenizer{}},
		Chunks:           chunks,
		Selector:         &EvidenceSelector{MaxChunks: 5, Policy: EvidencePolicyDirectFirst},
		CandidateLimit:   5,
		RRFK:             60,
		MinSemanticScore: minScore,
	}
}

func TestHybridEvidenceRetriever_MinSemanticScoreAbstention(t *testing.T) {
	// Cosine similarity between query [1,0] and doc [0.5, sqrt(0.75)] is 0.5.
	docs := []CodeDocument{
		{
			Chunk:     CodeChunk{ID: 1, SourceFile: "auth.go", Name: "Authenticate", Text: "func Authenticate() {}"},
			Embedding: []float64{0.5, math.Sqrt(0.75)},
		},
	}
	qVec := []float64{1, 0}

	t.Run("disabled mode preserves existing retrieval", func(t *testing.T) {
		r := newAbstentionTestRetriever(docs, qVec, 0)
		got, err := r.Retrieve("Authenticate")
		if err != nil {
			t.Fatalf("Retrieve() error = %v", err)
		}
		if len(got) != 1 || got[0].Chunk.Name != "Authenticate" {
			t.Fatalf("expected 1 hit with disabled abstention, got %+v", got)
		}
	})

	t.Run("exact boundary returns evidence", func(t *testing.T) {
		r := newAbstentionTestRetriever(docs, qVec, 0.5)
		got, err := r.Retrieve("Authenticate")
		if err != nil {
			t.Fatalf("Retrieve() error = %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("expected 1 hit at exact threshold 0.5, got %d", len(got))
		}
	})

	t.Run("below threshold abstains even with exact lexical match", func(t *testing.T) {
		r := newAbstentionTestRetriever(docs, qVec, 0.5001)
		got, err := r.Retrieve("Authenticate")
		if err != nil {
			t.Fatalf("Retrieve() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected abstention (0 hits) below threshold, got %+v", got)
		}
	})

	t.Run("no semantic hits abstains when threshold positive", func(t *testing.T) {
		r := newAbstentionTestRetriever(nil, qVec, 0.35)
		got, err := r.Retrieve("anything")
		if err != nil {
			t.Fatalf("Retrieve() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected abstention (0 hits) with no semantic hits, got %+v", got)
		}
	})

	t.Run("above threshold retrieves normally", func(t *testing.T) {
		r := newAbstentionTestRetriever(docs, qVec, 0.35)
		got, err := r.Retrieve("Authenticate")
		if err != nil {
			t.Fatalf("Retrieve() error = %v", err)
		}
		if len(got) != 1 || got[0].Chunk.Name != "Authenticate" {
			t.Fatalf("expected normal retrieval above threshold, got %+v", got)
		}
	})

	t.Run("invalid thresholds rejected", func(t *testing.T) {
		for _, bad := range []float64{-0.1, math.NaN(), math.Inf(1), math.Inf(-1)} {
			r := newAbstentionTestRetriever(docs, qVec, bad)
			if _, err := r.Retrieve("Authenticate"); err == nil {
				t.Errorf("Retrieve() with MinSemanticScore=%v expected error, got nil", bad)
			}
		}
	})
}
