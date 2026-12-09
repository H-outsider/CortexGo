package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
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
	chunks  map[string]*lexicalEntry
	options BM25Options
}

// lexicalEntry is an immutable indexed chunk with its BM25F term statistics
// precomputed at insert time, so queries never re-tokenize stored text.
// Entries are replaced, never mutated, which lets searches keep pointers to
// them after releasing the read lock.
type lexicalEntry struct {
	chunk Chunk
	// terms maps each token to its frequency in the content, title and
	// metadata fields respectively.
	terms   map[string][bm25Fields]int
	lengths [bm25Fields]int
}

const bm25Fields = 3

func newLexicalEntry(chunk Chunk) *lexicalEntry {
	entry := &lexicalEntry{chunk: cloneChunk(chunk)}
	fields := [bm25Fields][]string{tokenize(chunk.Text), tokenize(chunk.Title), metadataTokens(chunk.Metadata)}
	entry.terms = make(map[string][bm25Fields]int, len(fields[0]))
	for field, tokens := range fields {
		entry.lengths[field] = len(tokens)
		for _, token := range tokens {
			counts := entry.terms[token]
			counts[field]++
			entry.terms[token] = counts
		}
	}
	return entry
}

func NewInMemoryIndex() *InMemoryIndex {
	return &InMemoryIndex{chunks: make(map[string]*lexicalEntry), options: DefaultBM25Options()}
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
	return &InMemoryIndex{chunks: make(map[string]*lexicalEntry), options: options}, nil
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
	// Tokenize outside the write lock so searches are not blocked by it.
	entries := make([]*lexicalEntry, len(chunks))
	for n, chunk := range chunks {
		chunk = scopeChunk(ctx, chunk)
		if err := validateLexicalChunk(chunk); err != nil {
			return err
		}
		entries[n] = newLexicalEntry(chunk)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, entry := range entries {
		i.chunks[entry.chunk.ID] = entry
	}
	return nil
}

// addChunk inserts an already tenant-scoped chunk, e.g. one reloaded from a
// persistent vector index.
func (i *InMemoryIndex) addChunk(chunk Chunk) error {
	if err := validateLexicalChunk(chunk); err != nil {
		return err
	}
	entry := newLexicalEntry(chunk)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.chunks[chunk.ID] = entry
	return nil
}

func validateLexicalChunk(chunk Chunk) error {
	if chunk.ID == "" || strings.TrimSpace(chunk.Text) == "" {
		return fmt.Errorf("knowledge: chunk ID and text are required")
	}
	return nil
}

func (i *InMemoryIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	return i.SearchWithFilter(ctx, query, limit, nil)
}

func (i *InMemoryIndex) SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	terms := uniqueTerms(tokenize(query))
	if len(terms) == 0 {
		return nil, fmt.Errorf("knowledge: query is empty")
	}
	if limit <= 0 {
		limit = 10
	}
	tenantID := tenant.ID(ctx)
	i.mu.RLock()
	candidates := make([]*lexicalEntry, 0, len(i.chunks))
	for _, entry := range i.chunks {
		if entry.chunk.TenantID != tenantID || !matchesMetadata(entry.chunk.Metadata, filter) {
			continue
		}
		candidates = append(candidates, entry)
	}
	options := i.options
	i.mu.RUnlock()

	// Corpus statistics are relative to the visible candidate set (tenant and
	// metadata filter), and only the query terms' document frequencies matter.
	stats := newBM25Stats(candidates, terms)
	scored := make([]scoredItem[*lexicalEntry], 0, len(candidates))
	for _, entry := range candidates {
		if score := stats.score(terms, entry, options); score > 0 {
			scored = append(scored, scoredItem[*lexicalEntry]{score: score, id: entry.chunk.ID, item: entry})
		}
	}
	scored = topScored(scored, limit)
	results := make([]Result, len(scored))
	for n, item := range scored {
		chunk := cloneChunk(item.item.chunk)
		results[n] = Result{Chunk: chunk, Citation: CitationForChunk(chunk), Score: item.score, LexicalScore: item.score}
	}
	return results, nil
}

func (i *InMemoryIndex) RemoveDocument(ctx context.Context, documentID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	scopedID := tenant.ScopeID(ctx, documentID)
	i.mu.Lock()
	defer i.mu.Unlock()
	for id, entry := range i.chunks {
		if entry.chunk.DocumentID == scopedID {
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

// tokenize lowercases text and splits it into letter/digit words. Runs of Han
// characters additionally emit every single character and every bigram so
// Chinese text matches without a dictionary. Tokens are substrings of one
// lowered copy, so tokenizing allocates little beyond the result slice.
func tokenize(text string) []string {
	lowered := strings.ToLower(text)
	tokens := make([]string, 0, len(lowered)/6+1)
	wordStart, hanStart := -1, -1
	var hanOffsets []int
	flushWord := func(end int) {
		if wordStart >= 0 {
			tokens = append(tokens, lowered[wordStart:end])
			wordStart = -1
		}
	}
	flushHan := func(end int) {
		if hanStart < 0 {
			return
		}
		tokens = append(tokens, lowered[hanStart:end])
		hanOffsets = append(hanOffsets, end)
		for n := 0; n+1 < len(hanOffsets); n++ {
			tokens = append(tokens, lowered[hanOffsets[n]:hanOffsets[n+1]])
		}
		for n := 0; n+2 < len(hanOffsets); n++ {
			tokens = append(tokens, lowered[hanOffsets[n]:hanOffsets[n+2]])
		}
		hanStart = -1
		hanOffsets = hanOffsets[:0]
	}
	for offset, r := range lowered {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord(offset)
			if hanStart < 0 {
				hanStart = offset
			}
			hanOffsets = append(hanOffsets, offset)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan(offset)
			if wordStart < 0 {
				wordStart = offset
			}
		default:
			flushHan(offset)
			flushWord(offset)
		}
	}
	flushHan(len(lowered))
	flushWord(len(lowered))
	return tokens
}

// bm25Stats holds corpus statistics for one query over one candidate set.
type bm25Stats struct {
	df      []int // document frequency per query term, aligned with terms
	average [bm25Fields]float64
	size    int
}

func newBM25Stats(candidates []*lexicalEntry, terms []string) bm25Stats {
	stats := bm25Stats{df: make([]int, len(terms)), size: len(candidates)}
	for _, entry := range candidates {
		for field, length := range entry.lengths {
			stats.average[field] += float64(length)
		}
		for n, term := range terms {
			if _, ok := entry.terms[term]; ok {
				stats.df[n]++
			}
		}
	}
	if stats.size > 0 {
		for field := range stats.average {
			stats.average[field] /= float64(stats.size)
		}
	}
	return stats
}

func (s bm25Stats) score(terms []string, entry *lexicalEntry, options BM25Options) float64 {
	if s.size == 0 {
		return 0
	}
	weights := [bm25Fields]float64{options.ContentWeight, options.TitleWeight, options.MetadataWeight}
	var score float64
	for n, term := range terms {
		df := s.df[n]
		if df == 0 {
			continue
		}
		counts, ok := entry.terms[term]
		if !ok {
			continue
		}
		var weightedTF float64
		for field, count := range counts {
			frequency := float64(count)
			if frequency == 0 || weights[field] == 0 {
				continue
			}
			averageLength := s.average[field]
			lengthRatio := 1.0
			if averageLength > 0 {
				lengthRatio = float64(entry.lengths[field]) / averageLength
			}
			weightedTF += weights[field] * frequency / (1 - options.B + options.B*lengthRatio)
		}
		if weightedTF == 0 {
			continue
		}
		idf := math.Log(1 + (float64(s.size-df)+0.5)/(float64(df)+0.5))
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
