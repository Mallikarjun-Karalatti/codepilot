package retrieval

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

type Tokenizer interface {
	Tokenize(text string) []string
}

type CodeAwareTokenizer struct{}

var (
	acronymBoundary  = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
	camelBoundary    = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	lexicalStopwords = map[string]struct{}{
		"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {}, "be": {},
		"been": {}, "being": {}, "by": {}, "does": {}, "do": {}, "for": {}, "from": {},
		"how": {}, "in": {}, "into": {}, "is": {}, "it": {}, "of": {}, "on": {},
		"or": {}, "s": {}, "that": {}, "the": {}, "this": {}, "to": {}, "was": {},
		"were": {}, "what": {}, "when": {}, "where": {}, "which": {}, "who": {},
		"with": {},
	}
)

func (CodeAwareTokenizer) Tokenize(text string) []string {
	text = acronymBoundary.ReplaceAllString(text, `${1} ${2}`)
	text = camelBoundary.ReplaceAllString(text, `${1} ${2}`)
	var tokens []string
	var token strings.Builder
	flush := func() {
		if token.Len() == 0 {
			return
		}
		if normalized := normalizeLexicalToken(token.String()); normalized != "" {
			if _, stopword := lexicalStopwords[normalized]; !stopword {
				tokens = append(tokens, normalized)
			}
		}
		token.Reset()
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			token.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func normalizeLexicalToken(token string) string {
	token = strings.ToLower(token)
	// These common inflections share a stem, so "authentication" and
	// "AuthenticateUser" can match after tokenization.
	if strings.HasPrefix(token, "authentic") {
		return "authentic"
	}
	switch token {
	case "updated", "updating", "updates":
		return "update"
	}
	if strings.HasSuffix(token, "ies") && len(token) > 4 {
		token = strings.TrimSuffix(token, "ies") + "y"
	} else if strings.HasSuffix(token, "s") && !strings.HasSuffix(token, "ss") && len(token) > 3 {
		token = strings.TrimSuffix(token, "s")
	}
	return token
}

type LexicalScorer struct {
	Tokenizer Tokenizer
	Index     *LexicalIndex
}

const (
	lexicalFieldName uint8 = 1 << iota
	lexicalFieldParent
	lexicalFieldText

	lexicalNameWeight       = 5.0
	lexicalParentNameWeight = 2.0
	lexicalTextWeight       = 1.0
)

type lexicalPosting struct {
	docIdx    int
	fieldMask uint8
}

type LexicalIndex struct {
	DocumentCount      int
	DocumentFrequency  map[string]int
	docIDs             []int
	postings           map[string][]lexicalPosting
	isDefaultTokenizer bool
}

func isDefaultCodeAwareTokenizer(t Tokenizer) bool {
	switch t.(type) {
	case CodeAwareTokenizer, *CodeAwareTokenizer:
		return true
	default:
		return false
	}
}

// BuildLexicalIndex computes document frequencies and (for the stateless
// CodeAwareTokenizer) an immutable inverted posting list. Callers must not
// mutate the supplied chunks' Name, ParentName, or Text fields in place after
// calling BuildLexicalIndex without rebuilding the index.
func BuildLexicalIndex(chunks []CodeChunk, tokenizer Tokenizer) (*LexicalIndex, error) {
	if tokenizer == nil {
		return nil, fmt.Errorf("tokenizer must not be nil")
	}

	isDefault := isDefaultCodeAwareTokenizer(tokenizer)
	index := &LexicalIndex{
		DocumentCount:      len(chunks),
		DocumentFrequency:  make(map[string]int),
		docIDs:             make([]int, len(chunks)),
		isDefaultTokenizer: isDefault,
	}
	if isDefault {
		index.postings = make(map[string][]lexicalPosting)
	}
	for docIdx, chunk := range chunks {
		index.docIDs[docIdx] = chunk.ID
		docFields := make(map[string]uint8)
		for _, field := range []struct {
			text string
			mask uint8
		}{
			{chunk.Name, lexicalFieldName},
			{chunk.ParentName, lexicalFieldParent},
			{chunk.Text, lexicalFieldText},
		} {
			for _, token := range tokenizer.Tokenize(field.text) {
				docFields[token] |= field.mask
			}
		}
		for token, mask := range docFields {
			index.DocumentFrequency[token]++
			if isDefault {
				index.postings[token] = append(index.postings[token], lexicalPosting{
					docIdx:    docIdx,
					fieldMask: mask,
				})
			}
		}
	}
	return index, nil
}

// canRank reports whether the immutable posting table matches the supplied
// tokenizer and exact ordered chunk IDs. Callers must not mutate chunk content
// in place after calling BuildLexicalIndex.
func (index *LexicalIndex) canRank(tokenizer Tokenizer, chunks []CodeChunk) bool {
	if index == nil || !index.isDefaultTokenizer || index.postings == nil {
		return false
	}
	if !isDefaultCodeAwareTokenizer(tokenizer) {
		return false
	}
	if len(index.docIDs) != len(chunks) {
		return false
	}
	for i := range chunks {
		if chunks[i].ID != index.docIDs[i] {
			return false
		}
	}
	return true
}

// Rank scores chunks lexically and returns up to limit results ordered by
// descending score with stable original-slice tie-breaking. When scorer.Index
// has compatible precomputed postings for the exact ordered chunk IDs and
// stateless CodeAwareTokenizer, Rank avoids per-chunk re-tokenization;
// otherwise it falls back to the reference LexicalScorer.Score loop.
//
// Because compatibility checks chunk IDs and order rather than re-reading
// content, callers must not mutate chunk Name, ParentName, or Text fields in
// place after calling BuildLexicalIndex.
func (scorer *LexicalScorer) Rank(query string, chunks []CodeChunk, limit int) ([]CodeSearchResult, error) {
	if scorer == nil {
		return nil, fmt.Errorf("lexical scorer must not be nil")
	}
	if scorer.Tokenizer == nil {
		return nil, fmt.Errorf("tokenizer must not be nil")
	}
	if limit <= 0 || len(chunks) == 0 {
		return []CodeSearchResult{}, nil
	}
	if limit > len(chunks) {
		limit = len(chunks)
	}

	if !scorer.Index.canRank(scorer.Tokenizer, chunks) {
		return scorer.rankFallback(query, chunks, limit)
	}

	n := len(chunks)
	queryTokens := uniqueTokens(scorer.Tokenizer.Tokenize(query))
	if len(queryTokens) == 0 {
		out := make([]CodeSearchResult, limit)
		for i := 0; i < limit; i++ {
			out[i] = CodeSearchResult{Chunk: chunks[i], Score: 0}
		}
		return out, nil
	}

	// Accumulate per-field sums separately (name, parent, text) and combine at
	// the end to preserve bit-for-bit floating-point addition order with Score().
	fieldScores := make([]float64, n*3)
	touched := make([]bool, n)
	matched := make([]int, 0, limit)
	for _, tok := range queryTokens {
		postings := scorer.Index.postings[tok]
		if len(postings) == 0 {
			continue
		}
		idf := scorer.Index.IDF(tok)
		if idf == 0 {
			continue
		}
		for _, p := range postings {
			if p.fieldMask&lexicalFieldName != 0 {
				fieldScores[p.docIdx] += lexicalNameWeight * idf
			}
			if p.fieldMask&lexicalFieldParent != 0 {
				fieldScores[n+p.docIdx] += lexicalParentNameWeight * idf
			}
			if p.fieldMask&lexicalFieldText != 0 {
				fieldScores[2*n+p.docIdx] += lexicalTextWeight * idf
			}
			if !touched[p.docIdx] {
				touched[p.docIdx] = true
				matched = append(matched, p.docIdx)
			}
		}
	}

	type scoredIdx struct {
		idx   int
		score float64
	}
	scored := make([]scoredIdx, len(matched))
	for i, docIdx := range matched {
		scored[i] = scoredIdx{
			idx:   docIdx,
			score: fieldScores[docIdx] + fieldScores[n+docIdx] + fieldScores[2*n+docIdx],
		}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].idx < scored[j].idx
	})

	out := make([]CodeSearchResult, 0, limit)
	for _, item := range scored {
		out = append(out, CodeSearchResult{Chunk: chunks[item.idx], Score: item.score})
		if len(out) == limit {
			return out, nil
		}
	}
	for i := 0; i < n && len(out) < limit; i++ {
		if !touched[i] {
			out = append(out, CodeSearchResult{Chunk: chunks[i], Score: 0})
		}
	}
	return out, nil
}

func (scorer *LexicalScorer) rankFallback(query string, chunks []CodeChunk, limit int) ([]CodeSearchResult, error) {
	lexical := make([]CodeSearchResult, 0, len(chunks))
	for _, chunk := range chunks {
		score, _, err := scorer.Score(query, chunk)
		if err != nil {
			return nil, fmt.Errorf("score chunk %d lexically: %w", chunk.ID, err)
		}
		lexical = append(lexical, CodeSearchResult{Chunk: chunk, Score: score})
	}
	sort.SliceStable(lexical, func(i, j int) bool { return lexical[i].Score > lexical[j].Score })
	if len(lexical) > limit {
		lexical = lexical[:limit]
	}
	return lexical, nil
}

func (index *LexicalIndex) IDF(token string) float64 {
	if index == nil || index.DocumentCount == 0 {
		return 0
	}
	documentFrequency := index.DocumentFrequency[token]
	return math.Log(float64(index.DocumentCount+1) / float64(documentFrequency+1))
}

type LexicalMatchDetails struct {
	NameMatches       []string
	ParentNameMatches []string
	TextMatches       []string
}

func (scorer *LexicalScorer) Score(
	query string,
	chunk CodeChunk,
) (float64, LexicalMatchDetails, error) {
	if scorer == nil {
		return 0, LexicalMatchDetails{}, fmt.Errorf("lexical scorer must not be nil")
	}
	if scorer.Tokenizer == nil {
		return 0, LexicalMatchDetails{}, fmt.Errorf("tokenizer must not be nil")
	}

	queryTokens := uniqueTokens(scorer.Tokenizer.Tokenize(query))
	nameMatches := matchingTokens(queryTokens, scorer.Tokenizer.Tokenize(chunk.Name))
	parentMatches := matchingTokens(queryTokens, scorer.Tokenizer.Tokenize(chunk.ParentName))
	textMatches := matchingTokens(queryTokens, scorer.Tokenizer.Tokenize(chunk.Text))

	const (
		nameWeight       = 5.0
		parentNameWeight = 2.0
		textWeight       = 1.0
	)
	score := scorer.weightedMatches(nameMatches, nameWeight) +
		scorer.weightedMatches(parentMatches, parentNameWeight) +
		scorer.weightedMatches(textMatches, textWeight)

	return score, LexicalMatchDetails{
		NameMatches:       nameMatches,
		ParentNameMatches: parentMatches,
		TextMatches:       textMatches,
	}, nil
}

func (scorer *LexicalScorer) weightedMatches(matches []string, fieldWeight float64) float64 {
	score := 0.0
	for _, match := range matches {
		idf := 1.0
		if scorer.Index != nil {
			idf = scorer.Index.IDF(match)
		}
		score += fieldWeight * idf
	}
	return score
}

func uniqueTokens(tokens []string) []string {
	seen := make(map[string]struct{}, len(tokens))
	unique := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		unique = append(unique, token)
	}
	return unique
}

func matchingTokens(queryTokens, fieldTokens []string) []string {
	fieldSet := make(map[string]struct{}, len(fieldTokens))
	for _, token := range fieldTokens {
		fieldSet[token] = struct{}{}
	}
	matches := make([]string, 0)
	for _, token := range queryTokens {
		if _, ok := fieldSet[token]; ok {
			matches = append(matches, token)
		}
	}
	return matches
}
