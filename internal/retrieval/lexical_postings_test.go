package retrieval

import (
	"reflect"
	"strings"
	"sync"
	"testing"
)

type customSplitTokenizer struct {
	prefix string
}

func (c customSplitTokenizer) Tokenize(text string) []string {
	parts := strings.Fields(strings.ToLower(text))
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = c.prefix + p
	}
	return out
}

func assertRankMatchesFallback(t *testing.T, scorer *LexicalScorer, query string, chunks []CodeChunk, limit int) {
	t.Helper()
	got, err := scorer.Rank(query, chunks, limit)
	if err != nil {
		t.Fatalf("Rank(%q) error = %v", query, err)
	}
	want, err := scorer.rankFallback(query, chunks, limit)
	if err != nil {
		t.Fatalf("rankFallback(%q) error = %v", query, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Rank(%q) != reference fallback\ngot = %+v\nwant= %+v", query, got, want)
	}
}

func TestLexicalPostings_EquivalenceAndEdgeCases(t *testing.T) {
	chunks := []CodeChunk{
		{ID: 1, Name: "AuthHandler", ParentName: "Server", Text: "common func AuthHandler() { validate token }"},
		{ID: 2, Name: "ValidateToken", ParentName: "AuthService", Text: "common func ValidateToken(tok string) bool { return tok != \"\" }"},
		{ID: 3, Name: "TieOne", ParentName: "SharedParent", Text: "common alpha beta"},
		{ID: 4, Name: "TieTwo", ParentName: "SharedParent", Text: "common alpha beta"},
		{ID: 5, Name: "Unrelated", ParentName: "Misc", Text: "common something else entirely"},
	}

	idx, err := BuildLexicalIndex(chunks, CodeAwareTokenizer{})
	if err != nil {
		t.Fatalf("BuildLexicalIndex() error = %v", err)
	}
	scorer := &LexicalScorer{Tokenizer: CodeAwareTokenizer{}, Index: idx}
	if !idx.canRank(scorer.Tokenizer, chunks) {
		t.Fatal("expected postings fast path enabled for matching chunks and CodeAwareTokenizer")
	}
	if !idx.canRank(&CodeAwareTokenizer{}, chunks) {
		t.Fatal("expected postings fast path enabled for *CodeAwareTokenizer")
	}

	cases := []struct {
		name  string
		query string
		limit int
	}{
		{"multi_token_weighted", "AuthService ValidateToken auth", 5},
		{"duplicate_query_tokens", "token token ValidateToken ValidateToken", 3},
		{"universal_token_zero_idf", "common", 5},
		{"exact_ties_stable_order", "alpha beta SharedParent", 4},
		{"empty_query", "", 3},
		{"stopword_only_query", "the and of", 3},
		{"zero_matches", "zzzz_no_such_symbol", 3},
		{"limit_larger_than_len", "ValidateToken", 20},
		{"limit_zero", "ValidateToken", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRankMatchesFallback(t, scorer, tc.query, chunks, tc.limit)
		})
	}

	// Subset and reordered slices must NOT use postings (must fall back safely and match).
	t.Run("subset_falls_back", func(t *testing.T) {
		subset := chunks[:3]
		if idx.canRank(scorer.Tokenizer, subset) {
			t.Fatal("canRank must return false for subset")
		}
		assertRankMatchesFallback(t, scorer, "ValidateToken", subset, 3)
	})
	t.Run("reordered_same_length_falls_back", func(t *testing.T) {
		reordered := []CodeChunk{chunks[4], chunks[3], chunks[2], chunks[1], chunks[0]}
		if idx.canRank(scorer.Tokenizer, reordered) {
			t.Fatal("canRank must return false for reordered chunks")
		}
		assertRankMatchesFallback(t, scorer, "ValidateToken", reordered, 5)
	})
	t.Run("replaced_id_same_length_falls_back", func(t *testing.T) {
		replaced := append([]CodeChunk(nil), chunks...)
		replaced[1].ID = 999
		if idx.canRank(scorer.Tokenizer, replaced) {
			t.Fatal("canRank must return false for replaced chunk ID")
		}
		assertRankMatchesFallback(t, scorer, "ValidateToken", replaced, 5)
	})

	// Custom tokenizer must never reuse default postings (and vice versa).
	t.Run("custom_tokenizer_falls_back", func(t *testing.T) {
		customTok := customSplitTokenizer{prefix: "tok:"}
		if idx.canRank(customTok, chunks) {
			t.Fatal("canRank must return false when scorer uses custom tokenizer")
		}
		customScorer := &LexicalScorer{Tokenizer: customTok, Index: idx}
		assertRankMatchesFallback(t, customScorer, "ValidateToken", chunks, 3)

		customIdx, err := BuildLexicalIndex(chunks, customTok)
		if err != nil {
			t.Fatalf("BuildLexicalIndex(custom) error = %v", err)
		}
		if customIdx.canRank(customTok, chunks) {
			t.Fatal("custom tokenizer index must stay on fallback path")
		}
		customIdxScorer := &LexicalScorer{Tokenizer: customTok, Index: customIdx}
		assertRankMatchesFallback(t, customIdxScorer, "common alpha", chunks, 4)
	})

	// Score() remains unchanged and still returns LexicalMatchDetails.
	t.Run("score_details_unchanged", func(t *testing.T) {
		score, details, err := scorer.Score("AuthService ValidateToken", chunks[1])
		if err != nil {
			t.Fatalf("Score() error = %v", err)
		}
		if score <= 0 || len(details.NameMatches) == 0 || len(details.ParentNameMatches) == 0 {
			t.Fatalf("unexpected Score() result: score=%v details=%+v", score, details)
		}
	})

	// Concurrent Rank() calls must be race-free (index immutable after build).
	t.Run("concurrent_rank", func(t *testing.T) {
		var wg sync.WaitGroup
		const workers = 16
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					assertRankMatchesFallback(t, scorer, "AuthService ValidateToken alpha", chunks, 5)
				}
			}()
		}
		wg.Wait()
	})
}
