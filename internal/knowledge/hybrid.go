package knowledge

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"sort"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

type HybridIndex struct {
	lexical             *InMemoryIndex
	vector              VectorIndex
	embedder            EmbeddingModel
	alpha               float64
	reranker            Reranker
	candidateMultiplier int
}

// RerankCandidate exposes the first-stage scores to a reranker.
type RerankCandidate struct {
	Chunk        Chunk
	LexicalScore float64
	VectorScore  float64
	HybridScore  float64
}

// Reranker returns one score for each candidate, preserving candidate order.
// A higher score ranks first.
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []RerankCandidate) ([]float64, error)
}

type HybridOption func(*hybridConfig) error

type hybridConfig struct {
	lexicalOptions      BM25Options
	reranker            Reranker
	candidateMultiplier int
}

func WithBM25Options(options BM25Options) HybridOption {
	return func(config *hybridConfig) error {
		if err := validateBM25Options(options); err != nil {
			return err
		}
		config.lexicalOptions = options
		return nil
	}
}

func WithReranker(reranker Reranker) HybridOption {
	return func(config *hybridConfig) error {
		if reranker == nil {
			return fmt.Errorf("knowledge: reranker is required")
		}
		config.reranker = reranker
		return nil
	}
}

func WithHybridCandidateMultiplier(multiplier int) HybridOption {
	return func(config *hybridConfig) error {
		if multiplier < 1 {
			return fmt.Errorf("knowledge: hybrid candidate multiplier must be at least 1")
		}
		config.candidateMultiplier = multiplier
		return nil
	}
}

func NewHybridIndex(embedder EmbeddingModel, alpha float64, options ...HybridOption) (*HybridIndex, error) {
	return newHybridIndex(embedder, NewInMemoryVectorIndex(), alpha, options...)
}

// NewHybridIndexWithVectorDatabase builds hybrid search on a production vector
// store such as MilvusVectorStore or PGVectorStore. Model metadata is checked
// before the index is returned.
func NewHybridIndexWithVectorDatabase(embedder EmbeddingModel, vector VectorDatabase, alpha float64, options ...HybridOption) (*HybridIndex, error) {
	if vector == nil {
		return nil, fmt.Errorf("knowledge: vector database is required")
	}
	return newHybridIndex(embedder, vector, alpha, options...)
}

func newHybridIndex(embedder EmbeddingModel, vector VectorIndex, alpha float64, options ...HybridOption) (*HybridIndex, error) {
	if embedder == nil {
		return nil, fmt.Errorf("knowledge: embedding model is required")
	}
	if alpha < 0 || alpha > 1 {
		return nil, fmt.Errorf("knowledge: alpha must be between 0 and 1")
	}
	config := hybridConfig{lexicalOptions: DefaultBM25Options(), candidateMultiplier: 4}
	for _, option := range options {
		if option == nil {
			continue
		}
		if err := option(&config); err != nil {
			return nil, err
		}
	}
	if err := configureVectorIndex(vector, embedder); err != nil {
		return nil, err
	}
	lexical, err := NewInMemoryIndexWithOptions(config.lexicalOptions)
	if err != nil {
		return nil, err
	}
	return &HybridIndex{
		lexical: lexical, vector: vector, embedder: embedder, alpha: alpha,
		reranker: config.reranker, candidateMultiplier: config.candidateMultiplier,
	}, nil
}

// Add replaces document in both indexes. The document is split and embedded
// before the previous version is removed, so an invalid document or an
// embedding failure leaves the existing content searchable.
func (i *HybridIndex) Add(ctx context.Context, document Document) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	chunks, err := SplitDocument(document, ChunkOptions{})
	if err != nil {
		return err
	}
	texts := make([]string, len(chunks))
	for n := range chunks {
		texts[n] = chunks[n].Text
	}
	vectors, err := i.embedder.Embed(ctx, texts)
	if err != nil {
		return fmt.Errorf("knowledge: embed document %q: %w", document.ID, err)
	}
	if err := i.RemoveDocument(ctx, document.ID); err != nil {
		return err
	}
	if err := i.vector.Upsert(ctx, chunks, vectors); err != nil {
		return err
	}
	return i.lexical.UpsertChunks(ctx, chunks)
}

func (i *HybridIndex) RemoveDocument(ctx context.Context, documentID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if remover, ok := i.vector.(DocumentRemover); ok {
		if err := remover.RemoveDocument(ctx, documentID); err != nil {
			return err
		}
	}
	return i.lexical.RemoveDocument(ctx, documentID)
}

func (i *HybridIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	return i.SearchWithFilter(ctx, query, limit, nil)
}

func (i *HybridIndex) SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error) {
	queries, err := i.embedder.Embed(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("knowledge: embed query: %w", err)
	}
	if len(queries) != 1 {
		return nil, fmt.Errorf("knowledge: embedding model returned %d query vectors", len(queries))
	}
	if limit <= 0 {
		limit = 10
	}
	candidateLimit := limit * i.candidateMultiplier
	if candidateLimit < limit {
		candidateLimit = limit
	}
	lexical, err := i.lexical.SearchWithFilter(ctx, query, candidateLimit, filter)
	if err != nil {
		return nil, err
	}
	var vector []VectorResult
	if database, ok := i.vector.(interface {
		SearchVectorWithFilter(context.Context, []float64, int, MetadataFilter) ([]VectorResult, error)
	}); ok {
		vector, err = database.SearchVectorWithFilter(ctx, queries[0], candidateLimit, filter)
	} else {
		vector, err = i.vector.SearchVector(ctx, queries[0], candidateLimit)
	}
	if err != nil {
		return nil, err
	}
	resultsByID := make(map[string]Result)
	vectorMatches := make(map[string]struct{})
	for _, result := range lexical {
		combined := resultsByID[result.Chunk.ID]
		combined.Chunk = result.Chunk
		combined.LexicalScore = result.Score
		resultsByID[result.Chunk.ID] = combined
	}
	tenantID := tenant.ID(ctx)
	for _, result := range vector {
		// Vector stores are pluggable; never merge a row owned by another
		// tenant even if a store implementation fails to isolate it.
		if result.Chunk.TenantID != tenantID || !matchesMetadata(result.Chunk.Metadata, filter) {
			continue
		}
		combined := resultsByID[result.Chunk.ID]
		combined.Chunk = result.Chunk
		combined.VectorScore = result.Score
		resultsByID[result.Chunk.ID] = combined
		vectorMatches[result.Chunk.ID] = struct{}{}
	}
	results := make([]Result, 0, len(resultsByID))
	for id, result := range resultsByID {
		result.Citation = CitationForChunk(result.Chunk)
		result.Score = (1 - i.alpha) * normalizeScore(result.LexicalScore)
		if _, matched := vectorMatches[id]; matched {
			result.Score += i.alpha * normalizeVectorScore(result.VectorScore)
		}
		results = append(results, result)
	}
	sortResults(results)
	if i.reranker != nil && len(results) > 0 {
		candidates := make([]RerankCandidate, len(results))
		for index, result := range results {
			candidates[index] = RerankCandidate{
				Chunk: cloneChunk(result.Chunk), LexicalScore: result.LexicalScore,
				VectorScore: result.VectorScore, HybridScore: result.Score,
			}
		}
		rerankScores, err := i.reranker.Rerank(ctx, query, candidates)
		if err != nil {
			return nil, fmt.Errorf("knowledge: rerank results: %w", err)
		}
		if len(rerankScores) != len(results) {
			return nil, fmt.Errorf("knowledge: reranker returned %d scores for %d candidates", len(rerankScores), len(results))
		}
		for index, score := range rerankScores {
			if math.IsNaN(score) || math.IsInf(score, 0) {
				return nil, fmt.Errorf("knowledge: reranker returned invalid score at index %d", index)
			}
			results[index].RerankScore = score
			results[index].Score = score
		}
		sortResults(results)
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func sortResults(results []Result) {
	sort.Slice(results, func(a, b int) bool {
		if results[a].Score == results[b].Score {
			return results[a].Chunk.ID < results[b].Chunk.ID
		}
		return results[a].Score > results[b].Score
	})
}

func embeddingModelName(embedder EmbeddingModel) string {
	if descriptor, ok := embedder.(EmbeddingModelDescriptor); ok {
		if name := descriptor.EmbeddingModelName(); name != "" {
			return name
		}
	}
	if embedder == nil {
		return ""
	}
	return reflect.TypeOf(embedder).String()
}

func configureVectorIndex(index VectorIndex, embedder EmbeddingModel) error {
	metadataIndex, ok := index.(VectorMetadataIndex)
	if !ok {
		return nil
	}
	return metadataIndex.ConfigureEmbeddingModel(embeddingModelName(embedder))
}

func normalizeScore(score float64) float64 {
	if score <= 0 {
		return 0
	}
	return score / (score + 1)
}

func normalizeVectorScore(score float64) float64 {
	if score <= -1 {
		return 0
	}
	if score >= 1 {
		return 1
	}
	return (score + 1) / 2
}
