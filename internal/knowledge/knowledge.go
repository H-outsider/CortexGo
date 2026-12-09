package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

type Document struct {
	ID       string
	Title    string
	Content  string
	Source   string
	Pages    []DocumentPage
	Metadata map[string]string
}

type DocumentPage struct {
	Number  int    `json:"number"`
	Content string `json:"content"`
}

type Chunk struct {
	ID         string
	DocumentID string
	TenantID   string
	Title      string
	Text       string
	Ordinal    int
	Source     string
	Page       int
	Metadata   map[string]string
}

type ChunkOptions struct {
	MaxCharacters int
	Overlap       int
}

func SplitDocument(document Document, options ChunkOptions) ([]Chunk, error) {
	if strings.TrimSpace(document.ID) == "" {
		return nil, fmt.Errorf("knowledge: document ID is required")
	}
	if strings.TrimSpace(document.Content) == "" && len(document.Pages) == 0 {
		return nil, fmt.Errorf("knowledge: document content is required")
	}
	max := options.MaxCharacters
	if max <= 0 {
		max = 1200
	}
	overlap := options.Overlap
	if overlap < 0 || overlap >= max {
		return nil, fmt.Errorf("knowledge: overlap must be between 0 and max characters")
	}
	source := document.Source
	if source == "" {
		source = document.Metadata["source"]
	}
	type pageContent struct {
		number  int
		content string
	}
	pages := make([]pageContent, 0, len(document.Pages))
	if len(document.Pages) == 0 {
		pages = append(pages, pageContent{content: document.Content})
	} else {
		for _, page := range document.Pages {
			if strings.TrimSpace(page.Content) != "" {
				pages = append(pages, pageContent{number: page.Number, content: page.Content})
			}
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("knowledge: document content is required")
	}
	chunks := make([]Chunk, 0)
	ordinal := 0
	for _, page := range pages {
		runes := []rune(strings.TrimSpace(page.content))
		for start := 0; start < len(runes); {
			end := start + max
			if end > len(runes) {
				end = len(runes)
			}
			if end < len(runes) {
				if boundary := findBoundary(runes, start, end); boundary > start {
					end = boundary
				}
			}
			text := strings.TrimSpace(string(runes[start:end]))
			if text != "" {
				chunks = append(chunks, Chunk{
					ID: fmt.Sprintf("%s:%d", document.ID, ordinal), DocumentID: document.ID,
					Title: document.Title, Text: text, Ordinal: ordinal,
					Source: source, Page: page.number,
					Metadata: cloneMetadata(document.Metadata),
				})
				ordinal++
			}
			if end == len(runes) {
				break
			}
			// A sentence boundary can shorten the window below the overlap;
			// drop the overlap then so the next window always moves forward.
			next := end - overlap
			if next <= start {
				next = end
			}
			start = next
		}
	}
	return chunks, nil
}

// findBoundary returns the last whitespace or sentence-ending position in
// text[start:end], ignoring the first quarter of the window so chunks never
// become too short.
func findBoundary(text []rune, start, end int) int {
	for i := end; i > start+(end-start)/4; i-- {
		if unicode.IsSpace(text[i-1]) || strings.ContainsRune("。！？.!?", text[i-1]) {
			return i
		}
	}
	return end
}

type Result struct {
	Chunk        Chunk
	Citation     Citation
	Score        float64
	LexicalScore float64
	VectorScore  float64
	RerankScore  float64
}

type Citation struct {
	ID           string `json:"citation_id"`
	DocumentID   string `json:"document_id"`
	Source       string `json:"source,omitempty"`
	Page         int    `json:"page,omitempty"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
}

func CitationForChunk(chunk Chunk) Citation {
	documentID := publicDocumentID(chunk)
	source := chunk.Source
	if source == "" {
		source = chunk.Metadata["source"]
	}
	page := chunk.Page
	if page == 0 {
		if parsed, err := strconv.Atoi(chunk.Metadata["page"]); err == nil {
			page = parsed
		}
	}
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%d", chunk.TenantID, documentID, page, chunk.Ordinal)
	digest := sha256.Sum256([]byte(identity))
	return Citation{
		ID: "cit_" + hex.EncodeToString(digest[:16]), DocumentID: documentID,
		Source: source, Page: page, ChunkOrdinal: chunk.Ordinal,
	}
}

func publicDocumentID(chunk Chunk) string {
	prefix := chunk.TenantID + "\x00"
	if chunk.TenantID != "" && strings.HasPrefix(chunk.DocumentID, prefix) {
		return strings.TrimPrefix(chunk.DocumentID, prefix)
	}
	return chunk.DocumentID
}

type Index interface {
	Add(ctx context.Context, document Document) error
	Search(ctx context.Context, query string, limit int) ([]Result, error)
}

// ChunkIndex accepts already-split chunks. It is used by asynchronous import
// pipelines to avoid splitting a large document again during indexing.
type ChunkIndex interface {
	UpsertChunks(context.Context, []Chunk) error
}

// MetadataFilter matches chunks whose metadata contains all requested values.
type MetadataFilter map[string]string

type FilteredIndex interface {
	SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error)
}

type DocumentRemover interface {
	RemoveDocument(ctx context.Context, documentID string) error
}

type InMemoryIndex struct {
	mu      sync.RWMutex
	chunks  map[string]Chunk
	options BM25Options
}

func NewInMemoryIndex() *InMemoryIndex {
	return &InMemoryIndex{chunks: make(map[string]Chunk), options: DefaultBM25Options()}
}

// BM25Options controls BM25F scoring across content, title, and metadata.
type BM25Options struct {
	K1             float64
	B              float64
	ContentWeight  float64
	TitleWeight    float64
	MetadataWeight float64
}

func DefaultBM25Options() BM25Options {
	return BM25Options{K1: 1.2, B: 0.75, ContentWeight: 1, TitleWeight: 2, MetadataWeight: 1.25}
}

func NewInMemoryIndexWithOptions(options BM25Options) (*InMemoryIndex, error) {
	if err := validateBM25Options(options); err != nil {
		return nil, err
	}
	return &InMemoryIndex{chunks: make(map[string]Chunk), options: options}, nil
}

func (i *InMemoryIndex) Add(ctx context.Context, document Document) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	chunks, err := SplitDocument(document, ChunkOptions{})
	if err != nil {
		return err
	}
	return i.UpsertChunks(ctx, chunks)
}

func (i *InMemoryIndex) UpsertChunks(ctx context.Context, chunks []Chunk) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, chunk := range chunks {
		chunk = scopeChunk(ctx, chunk)
		if err := i.addChunkLocked(chunk); err != nil {
			return err
		}
	}
	return nil
}

func (i *InMemoryIndex) addChunk(chunk Chunk) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.addChunkLocked(chunk)
}

func (i *InMemoryIndex) addChunkLocked(chunk Chunk) error {
	if chunk.ID == "" || strings.TrimSpace(chunk.Text) == "" {
		return fmt.Errorf("knowledge: chunk ID and text are required")
	}
	i.chunks[chunk.ID] = cloneChunk(chunk)
	return nil
}

func (i *InMemoryIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	return i.SearchWithFilter(ctx, query, limit, nil)
}

func (i *InMemoryIndex) SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	terms := tokenize(query)
	if len(terms) == 0 {
		return nil, fmt.Errorf("knowledge: query is empty")
	}
	if limit <= 0 {
		limit = 10
	}
	i.mu.RLock()
	candidates := make([]Chunk, 0, len(i.chunks))
	for _, chunk := range i.chunks {
		if tenantID := tenant.ID(ctx); chunk.TenantID != tenantID {
			continue
		}
		if !matchesMetadata(chunk.Metadata, filter) {
			continue
		}
		candidates = append(candidates, cloneChunk(chunk))
	}
	options := i.options
	i.mu.RUnlock()
	corpus := newBM25Corpus(candidates)
	results := make([]Result, 0, len(candidates))
	for _, chunk := range candidates {
		score := corpus.score(uniqueTerms(terms), chunk, options)
		if score > 0 {
			results = append(results, Result{Chunk: chunk, Citation: CitationForChunk(chunk), Score: score, LexicalScore: score})
		}
	}
	sort.Slice(results, func(a, b int) bool {
		if results[a].Score == results[b].Score {
			return results[a].Chunk.ID < results[b].Chunk.ID
		}
		return results[a].Score > results[b].Score
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func (i *InMemoryIndex) RemoveDocument(ctx context.Context, documentID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for id, chunk := range i.chunks {
		if chunk.DocumentID == tenant.ScopeID(ctx, documentID) {
			delete(i.chunks, id)
		}
	}
	return nil
}

func scopeChunk(ctx context.Context, chunk Chunk) Chunk {
	tenantID := tenant.ID(ctx)
	chunk.TenantID = tenantID
	chunk.ID = tenant.ScopeID(ctx, chunk.ID)
	chunk.DocumentID = tenant.ScopeID(ctx, chunk.DocumentID)
	return chunk
}

func matchesMetadata(metadata map[string]string, filter MetadataFilter) bool {
	for key, value := range filter {
		if metadata == nil || metadata[key] != value {
			return false
		}
	}
	return true
}

func tokenize(text string) []string {
	var tokens []string
	var word []rune
	var han []rune
	flush := func() {
		if len(word) > 0 {
			tokens = append(tokens, string(word))
			word = word[:0]
		}
	}
	flushHan := func() {
		if len(han) == 0 {
			return
		}
		tokens = append(tokens, string(han))
		for _, r := range han {
			tokens = append(tokens, string(r))
		}
		for i := 0; i+1 < len(han); i++ {
			tokens = append(tokens, string(han[i:i+2]))
		}
		han = han[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flush()
		}
	}
	flushHan()
	flush()
	return tokens
}

type bm25Document struct {
	content  map[string]int
	title    map[string]int
	metadata map[string]int
	lengths  [3]int
}

type bm25Corpus struct {
	documents map[string]bm25Document
	df        map[string]int
	average   [3]float64
	size      int
}

func newBM25Corpus(chunks []Chunk) bm25Corpus {
	corpus := bm25Corpus{documents: make(map[string]bm25Document, len(chunks)), df: make(map[string]int), size: len(chunks)}
	for _, chunk := range chunks {
		fields := [][]string{tokenize(chunk.Text), tokenize(chunk.Title), metadataTokens(chunk.Metadata)}
		document := bm25Document{}
		document.content = tokenCounts(fields[0])
		document.title = tokenCounts(fields[1])
		document.metadata = tokenCounts(fields[2])
		seen := make(map[string]struct{})
		for field, tokens := range fields {
			document.lengths[field] = len(tokens)
			corpus.average[field] += float64(len(tokens))
			for _, token := range tokens {
				seen[token] = struct{}{}
			}
		}
		for token := range seen {
			corpus.df[token]++
		}
		corpus.documents[chunk.ID] = document
	}
	if corpus.size > 0 {
		for field := range corpus.average {
			corpus.average[field] /= float64(corpus.size)
		}
	}
	return corpus
}

func (c bm25Corpus) score(terms []string, chunk Chunk, options BM25Options) float64 {
	document, ok := c.documents[chunk.ID]
	if !ok || c.size == 0 {
		return 0
	}
	fields := []map[string]int{document.content, document.title, document.metadata}
	weights := []float64{options.ContentWeight, options.TitleWeight, options.MetadataWeight}
	var score float64
	for _, term := range terms {
		df := c.df[term]
		if df == 0 {
			continue
		}
		var weightedTF float64
		for field, counts := range fields {
			frequency := float64(counts[term])
			if frequency == 0 || weights[field] == 0 {
				continue
			}
			averageLength := c.average[field]
			lengthRatio := 1.0
			if averageLength > 0 {
				lengthRatio = float64(document.lengths[field]) / averageLength
			}
			weightedTF += weights[field] * frequency / (1 - options.B + options.B*lengthRatio)
		}
		if weightedTF == 0 {
			continue
		}
		idf := math.Log(1 + (float64(c.size-df)+0.5)/(float64(df)+0.5))
		score += idf * ((options.K1 + 1) * weightedTF) / (options.K1 + weightedTF)
	}
	return score
}

func validateBM25Options(options BM25Options) error {
	if options.K1 <= 0 {
		return fmt.Errorf("knowledge: BM25 K1 must be positive")
	}
	if options.B < 0 || options.B > 1 {
		return fmt.Errorf("knowledge: BM25 B must be between 0 and 1")
	}
	if options.ContentWeight < 0 || options.TitleWeight < 0 || options.MetadataWeight < 0 {
		return fmt.Errorf("knowledge: BM25 field weights cannot be negative")
	}
	if options.ContentWeight+options.TitleWeight+options.MetadataWeight == 0 {
		return fmt.Errorf("knowledge: at least one BM25 field weight must be positive")
	}
	return nil
}

func tokenCounts(tokens []string) map[string]int {
	counts := make(map[string]int, len(tokens))
	for _, token := range tokens {
		counts[token]++
	}
	return counts
}

func uniqueTerms(terms []string) []string {
	seen := make(map[string]struct{}, len(terms))
	unique := make([]string, 0, len(terms))
	for _, term := range terms {
		if _, exists := seen[term]; exists {
			continue
		}
		seen[term] = struct{}{}
		unique = append(unique, term)
	}
	return unique
}

func metadataTokens(metadata map[string]string) []string {
	var tokens []string
	for key, value := range metadata {
		tokens = append(tokens, tokenize(key)...)
		tokens = append(tokens, tokenize(value)...)
	}
	return tokens
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func cloneMetadata(metadata map[string]string) map[string]string {
	if metadata == nil {
		return nil
	}
	clone := make(map[string]string, len(metadata))
	for key, value := range metadata {
		clone[key] = value
	}
	return clone
}

func cloneChunk(chunk Chunk) Chunk {
	chunk.Metadata = cloneMetadata(chunk.Metadata)
	return chunk
}
