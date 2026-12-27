package retrieval

import (
	"fmt"
	"math"
)

// HybridEvidenceRetriever owns the measured retrieval sequence: semantic and
// lexical top-K, RRF fusion, graph expansion, then Direct-First selection.
type HybridEvidenceRetriever struct {
	SemanticSearch *CodeSearchEngine
	LexicalScorer  *LexicalScorer
	Chunks         []CodeChunk
	Graph          *CodeRelationshipGraph
	Selector       *EvidenceSelector
	CandidateLimit int
	RRFK           int
	// MinSemanticScore is an optional, caller-configured abstention floor checked
	// against the highest pre-fusion semantic similarity score before RRF.
	// Zero disables abstention (preserving existing behavior). Thresholds are
	// model- and corpus-dependent; for example, 0.35 is only an experimental
	// observation from Phase 4.3 external Go repos (mux, zap) and is not a
	// universally valid default (CodePilot's self-eval had pos/neg overlap).
	MinSemanticScore float64
}

func (retriever *HybridEvidenceRetriever) Retrieve(question string) ([]EvidenceCandidate, error) {
	if retriever == nil {
		return nil, fmt.Errorf("hybrid evidence retriever must not be nil")
	}
	if retriever.SemanticSearch == nil {
		return nil, fmt.Errorf("semantic search engine must not be nil")
	}
	if retriever.LexicalScorer == nil {
		return nil, fmt.Errorf("lexical scorer must not be nil")
	}
	if retriever.Selector == nil {
		return nil, fmt.Errorf("evidence selector must not be nil")
	}
	if retriever.CandidateLimit <= 0 {
		return nil, fmt.Errorf("candidate limit must be greater than 0")
	}
	rrfK := retriever.RRFK
	if rrfK == 0 {
		rrfK = 60
	}
	if rrfK < 0 {
		return nil, fmt.Errorf("RRF k must not be negative")
	}
	if math.IsNaN(retriever.MinSemanticScore) || math.IsInf(retriever.MinSemanticScore, 0) || retriever.MinSemanticScore < 0 {
		return nil, fmt.Errorf("min semantic score must be finite and non-negative: %v", retriever.MinSemanticScore)
	}

	semantic, err := retriever.SemanticSearch.Search(question, retriever.CandidateLimit)
	if err != nil {
		return nil, fmt.Errorf("semantic retrieval: %w", err)
	}
	if retriever.MinSemanticScore > 0 {
		if len(semantic) == 0 {
			return []EvidenceCandidate{}, nil
		}
		maxScore := semantic[0].Score
		for _, res := range semantic[1:] {
			if res.Score > maxScore {
				maxScore = res.Score
			}
		}
		if maxScore < retriever.MinSemanticScore {
			return []EvidenceCandidate{}, nil
		}
	}
	chunks := retriever.Chunks
	if chunks == nil {
		chunks = make([]CodeChunk, 0, len(retriever.SemanticSearch.Documents))
		for _, document := range retriever.SemanticSearch.Documents {
			chunks = append(chunks, document.Chunk)
		}
	}
	lexical, err := retriever.LexicalScorer.Rank(question, chunks, retriever.CandidateLimit)
	if err != nil {
		return nil, fmt.Errorf("lexical retrieval: %w", err)
	}
	hybrid, err := ReciprocalRankFusion(semantic, lexical, rrfK)
	if err != nil {
		return nil, fmt.Errorf("fuse retrieval rankings: %w", err)
	}
	if len(hybrid) > retriever.CandidateLimit {
		hybrid = hybrid[:retriever.CandidateLimit]
	}
	direct := make([]CodeSearchResult, len(hybrid))
	for i, result := range hybrid {
		direct[i] = CodeSearchResult{Chunk: result.Chunk, Score: result.CombinedScore}
	}

	return retriever.SelectHybrid(direct)
}

// SelectHybrid expands and selects a previously fused candidate list. Keeping
// this stage separate lets evaluations compare policies on identical RRF input.
func (retriever *HybridEvidenceRetriever) SelectHybrid(direct []CodeSearchResult) ([]EvidenceCandidate, error) {
	if retriever == nil {
		return nil, fmt.Errorf("hybrid evidence retriever must not be nil")
	}
	if retriever.Selector == nil {
		return nil, fmt.Errorf("evidence selector must not be nil")
	}
	var evidence []EvidenceCandidate
	var err error
	if retriever.Graph == nil {
		evidence = make([]EvidenceCandidate, len(direct))
		for i, result := range direct {
			evidence[i] = EvidenceCandidate{Chunk: result.Chunk, Origin: EvidenceDirect, Score: result.Score}
		}
	} else {
		evidence, err = retriever.Graph.ExpandCallsAndParents(direct)
		if err != nil {
			return nil, fmt.Errorf("expand structural evidence: %w", err)
		}
	}
	selected, err := retriever.Selector.SelectEvidence(evidence)
	if err != nil {
		return nil, fmt.Errorf("select evidence: %w", err)
	}
	return selected, nil
}
