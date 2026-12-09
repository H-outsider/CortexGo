package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// poisonIndex is a removable index whose Add fails for documents containing
// "poison", used to drive rollback paths.
type poisonIndex struct{ *InMemoryIndex }

var errPoison = errors.New("poisoned document")

func (p poisonIndex) Add(ctx context.Context, document Document) error {
	if strings.Contains(document.Content, "poison") {
		return errPoison
	}
	return p.InMemoryIndex.Add(ctx, document)
}

// plainIndex supports removal but not metadata filtering.
type plainIndex struct{ inner *InMemoryIndex }

func (p plainIndex) Add(ctx context.Context, document Document) error {
	return p.inner.Add(ctx, document)
}
func (p plainIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	return p.inner.Search(ctx, query, limit)
}
func (p plainIndex) RemoveDocument(ctx context.Context, documentID string) error {
	return p.inner.RemoveDocument(ctx, documentID)
}

func searchTexts(t *testing.T, index Index, query string) []string {
	t.Helper()
	results, err := index.Search(context.Background(), query, 10)
	if err != nil {
		t.Fatal(err)
	}
	texts := make([]string, len(results))
	for n, result := range results {
		texts[n] = result.Chunk.Text
	}
	return texts
}

// breakDirectory replaces dir with a regular file so any later write into it
// fails.
func breakDirectory(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestVersionedIndexRestoresPreviousVersionWhenIndexingFails(t *testing.T) {
	ctx := context.Background()
	versioned, err := NewVersionedIndex(poisonIndex{NewInMemoryIndex()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := versioned.Add(ctx, Document{ID: "doc", Content: "healthy original"}); err != nil {
		t.Fatal(err)
	}
	if err := versioned.Add(ctx, Document{ID: "doc", Content: "poison replacement"}); !errors.Is(err, errPoison) {
		t.Fatalf("error=%v", err)
	}
	if got := searchTexts(t, versioned, "original"); len(got) != 1 || got[0] != "healthy original" {
		t.Fatalf("search after failed add=%q", got)
	}
	if versions := versioned.Versions(ctx, "doc"); len(versions) != 1 {
		t.Fatalf("failed add recorded a version: %#v", versions)
	}
	if _, err := versioned.Rollback(ctx, "doc", "v9"); !errors.Is(err, ErrDocumentVersionNotFound) {
		t.Fatalf("rollback error=%v", err)
	}
	if err := versioned.DeleteVersion(ctx, "doc", "v9"); !errors.Is(err, ErrDocumentVersionNotFound) {
		t.Fatalf("delete error=%v", err)
	}
	if err := versioned.RemoveDocument(ctx, "doc"); err != nil {
		t.Fatal(err)
	}
	if got := searchTexts(t, versioned, "original"); len(got) != 0 {
		t.Fatalf("removed document still searchable: %q", got)
	}
	if _, ok := versioned.CurrentVersion(ctx, "doc"); ok {
		t.Fatal("removed document still has a current version")
	}
}

func TestVersionedIndexUndoesIndexingWhenCatalogWriteFails(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "catalog")
	versions, err := OpenVersionStore(filepath.Join(dir, "versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	versioned, err := NewVersionedIndex(NewInMemoryIndex(), versions)
	if err != nil {
		t.Fatal(err)
	}
	if err := versioned.Add(ctx, Document{ID: "kept", Content: "kept original"}); err != nil {
		t.Fatal(err)
	}
	breakDirectory(t, dir)
	if err := versioned.Add(ctx, Document{ID: "kept", Content: "kept replacement"}); err == nil {
		t.Fatal("expected catalog write failure")
	}
	if err := versioned.Add(ctx, Document{ID: "new", Content: "brand new"}); err == nil {
		t.Fatal("expected catalog write failure")
	}
	if got := searchTexts(t, versioned, "kept"); len(got) != 1 || got[0] != "kept original" {
		t.Fatalf("existing document not restored: %q", got)
	}
	if got := searchTexts(t, versioned, "brand"); len(got) != 0 {
		t.Fatalf("uncatalogued document remained searchable: %q", got)
	}
	if err := versioned.RemoveDocument(ctx, "kept"); err == nil {
		t.Fatal("expected catalog write failure on remove")
	}
	if got := searchTexts(t, versioned, "kept"); len(got) != 1 {
		t.Fatalf("failed removal did not restore index: %q", got)
	}
}

func TestVersionedIndexFilterSupport(t *testing.T) {
	ctx := context.Background()
	if _, err := NewVersionedIndex(nil, nil); err == nil {
		t.Fatal("expected nil index error")
	}
	if _, err := NewVersionedIndex(staticSearchIndex{}, nil); !errors.Is(err, ErrDocumentRemovalUnsupported) {
		t.Fatalf("error=%v", err)
	}
	plain, err := NewVersionedIndex(plainIndex{NewInMemoryIndex()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.Add(ctx, Document{ID: "doc", Content: "plain text", Metadata: map[string]string{"team": "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := plain.SearchWithFilter(ctx, "plain", 5, MetadataFilter{"team": "a"}); err == nil {
		t.Fatal("expected unsupported filter error")
	}
	if results, err := plain.SearchWithFilter(ctx, "plain", 5, nil); err != nil || len(results) != 1 {
		t.Fatalf("results=%#v err=%v", results, err)
	}
	filtered, err := NewVersionedIndex(NewInMemoryIndex(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := filtered.Add(ctx, Document{ID: "doc", Content: "filtered text", Metadata: map[string]string{"team": "a"}}); err != nil {
		t.Fatal(err)
	}
	if results, err := filtered.SearchWithFilter(ctx, "filtered", 5, MetadataFilter{"team": "b"}); err != nil || len(results) != 0 {
		t.Fatalf("results=%#v err=%v", results, err)
	}
}

type staticSearchIndex struct{}

func (staticSearchIndex) Add(context.Context, Document) error { return nil }
func (staticSearchIndex) Search(context.Context, string, int) ([]Result, error) {
	return nil, nil
}

func TestVersionStoreFailureAndValidationPaths(t *testing.T) {
	ctx := context.Background()
	if _, err := OpenVersionStore(""); err == nil {
		t.Fatal("expected empty path error")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVersionStore(corrupt); err == nil {
		t.Fatal("expected decode error")
	}
	null := filepath.Join(t.TempDir(), "null.json")
	if err := os.WriteFile(null, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenVersionStore(null); err != nil || store.histories == nil {
		t.Fatalf("store=%#v err=%v", store, err)
	}

	store := NewVersionStore()
	if _, _, err := store.AddContext(ctx, Document{}); err == nil {
		t.Fatal("expected missing ID error")
	}
	version, created := store.Add(Document{ID: "doc", Content: "one"})
	if !created || version.Version != "v1" {
		t.Fatalf("version=%#v created=%v", version, created)
	}
	if _, created := store.Add(Document{ID: "doc", Content: "one"}); created {
		t.Fatal("identical content created a new version")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := store.AddContext(canceled, Document{ID: "doc", Content: "two"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled add error=%v", err)
	}
	if _, err := store.Rollback(canceled, "doc", "v1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled rollback error=%v", err)
	}
	if err := store.DeleteVersion(canceled, "doc", "v1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delete error=%v", err)
	}

	dir := filepath.Join(t.TempDir(), "store")
	persistent, err := OpenVersionStore(filepath.Join(dir, "versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := persistent.AddContext(ctx, Document{ID: "doc", Content: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := persistent.AddContext(ctx, Document{ID: "doc", Content: "two"}); err != nil {
		t.Fatal(err)
	}
	breakDirectory(t, dir)
	if _, _, err := persistent.AddContext(ctx, Document{ID: "other", Content: "x"}); err == nil {
		t.Fatal("expected write failure")
	}
	if _, err := persistent.Rollback(ctx, "doc", "v1"); err == nil {
		t.Fatal("expected write failure")
	}
	if err := persistent.DeleteVersion(ctx, "doc", "v2"); err == nil {
		t.Fatal("expected write failure")
	}
	if err := persistent.DeleteDocument(ctx, "doc"); err == nil {
		t.Fatal("expected write failure")
	}
	if current, ok := persistent.Current(ctx, "doc"); !ok || current.Version != "v2" || len(persistent.ListContext(ctx, "doc")) != 2 {
		t.Fatalf("failed writes changed state: current=%#v ok=%v", current, ok)
	}
	if len(persistent.ListContext(ctx, "other")) != 0 {
		t.Fatal("failed add left a version behind")
	}
}

type badReranker struct{ scores []float64 }

func (r badReranker) Rerank(context.Context, string, []RerankCandidate) ([]float64, error) {
	if r.scores == nil {
		return nil, errors.New("reranker down")
	}
	return r.scores, nil
}

func TestHybridIndexValidatesOptionsAndRerankerOutput(t *testing.T) {
	if _, err := NewHybridIndex(nil, .5); err == nil {
		t.Fatal("expected missing embedder error")
	}
	for _, alpha := range []float64{-.1, 1.1} {
		if _, err := NewHybridIndex(testEmbedder{}, alpha); err == nil {
			t.Fatalf("alpha %v accepted", alpha)
		}
	}
	if _, err := NewHybridIndexWithVectorDatabase(testEmbedder{}, nil, .5); err == nil {
		t.Fatal("expected missing vector database error")
	}
	invalid := []HybridOption{
		WithBM25Options(BM25Options{K1: 0, B: .5, ContentWeight: 1}),
		WithReranker(nil),
		WithHybridCandidateMultiplier(0),
	}
	for n, option := range invalid {
		if _, err := NewHybridIndex(testEmbedder{}, .5, option); err == nil {
			t.Fatalf("invalid option %d accepted", n)
		}
	}
	custom := DefaultBM25Options()
	custom.TitleWeight = 0
	if _, err := NewHybridIndex(testEmbedder{}, .5, nil, WithBM25Options(custom), WithHybridCandidateMultiplier(1)); err != nil {
		t.Fatal(err)
	}

	for name, reranker := range map[string]Reranker{
		"error":       badReranker{},
		"wrong count": badReranker{scores: []float64{1, 2, 3}},
		"nan score":   badReranker{scores: []float64{math.NaN()}},
		"inf score":   badReranker{scores: []float64{math.Inf(1)}},
	} {
		t.Run(name, func(t *testing.T) {
			index, err := NewHybridIndex(testEmbedder{}, .5, WithReranker(reranker))
			if err != nil {
				t.Fatal(err)
			}
			if err := index.Add(context.Background(), Document{ID: "a", Content: "Apple"}); err != nil {
				t.Fatal(err)
			}
			if _, err := index.Search(context.Background(), "Apple", 1); err == nil {
				t.Fatal("expected reranker error")
			}
		})
	}
}

type wrongCountEmbedder struct{}

func (wrongCountEmbedder) Embed(context.Context, []string) ([][]float64, error) {
	return [][]float64{{1, 0}, {0, 1}}, nil
}

func TestHybridIndexRejectsBadQueryEmbeddingAndCanceledContext(t *testing.T) {
	index, err := NewHybridIndex(wrongCountEmbedder{}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := index.Search(context.Background(), "query", 1); err == nil {
		t.Fatal("expected query vector count error")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	healthy, err := NewHybridIndex(testEmbedder{}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if err := healthy.Add(canceled, Document{ID: "a", Content: "Apple"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("add error=%v", err)
	}
	if err := healthy.RemoveDocument(canceled, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("remove error=%v", err)
	}
}

func TestAsyncImporterRestoresPreviousDocumentWhenIndexingFails(t *testing.T) {
	index := poisonIndex{NewInMemoryIndex()}
	versions := NewVersionStore()
	good := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "healthy original"}}, index, versions)
	waitForImportStatus(t, good, ImportStatusCompleted)

	bad := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "poison replacement"}}, index, versions)
	progress := waitForImportStatus(t, bad, ImportStatusFailed)
	if progress.FailedStage != ImportStageIndexing || !errors.Is(progress.Err, errPoison) {
		t.Fatalf("progress=%#v", progress)
	}
	if got := searchTexts(t, index, "original"); len(got) != 1 || got[0] != "healthy original" {
		t.Fatalf("previous document not restored: %q", got)
	}
	if current, ok := versions.Current(context.Background(), "doc"); !ok || current.Document.Content != "healthy original" {
		t.Fatalf("current=%#v ok=%v", current, ok)
	}
}

func TestAsyncImporterUndoesIndexingWhenCatalogWriteFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalog")
	versions, err := OpenVersionStore(filepath.Join(dir, "versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	breakDirectory(t, dir)
	index := NewInMemoryIndex()
	importer := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "uncatalogued text"}}, index, versions)
	progress := waitForImportStatus(t, importer, ImportStatusFailed)
	if progress.FailedStage != ImportStageIndexing {
		t.Fatalf("progress=%#v", progress)
	}
	if got := searchTexts(t, index, "uncatalogued"); len(got) != 0 {
		t.Fatalf("uncatalogued document remained searchable: %q", got)
	}
}

type failingLoader struct{ err error }

func (l failingLoader) Load(string) (Document, error) { return Document{}, l.err }

func TestAsyncImporterReportsParseAndSplitFailures(t *testing.T) {
	if _, err := NewAsyncImporter(nil, nil, nil).Submit(context.Background(), "x"); err == nil {
		t.Fatal("expected dependency error")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewAsyncImporter(staticLoader{}, NewInMemoryIndex(), nil).Submit(canceled, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submit error=%v", err)
	}
	parseErr := errors.New("unreadable")
	progress := waitForImportStatus(t, NewAsyncImporter(failingLoader{parseErr}, NewInMemoryIndex(), nil), ImportStatusFailed)
	if progress.FailedStage != ImportStageParsing || !errors.Is(progress.Err, parseErr) {
		t.Fatalf("progress=%#v", progress)
	}
	progress = waitForImportStatus(t, NewAsyncImporter(staticLoader{Document{ID: "empty"}}, NewInMemoryIndex(), nil), ImportStatusFailed)
	if progress.FailedStage != ImportStageSplitting {
		t.Fatalf("progress=%#v", progress)
	}
	if _, ok := NewAsyncImporter(staticLoader{}, NewInMemoryIndex(), nil).Progress("missing"); ok {
		t.Fatal("unknown job reported progress")
	}
}

func waitForImportStatus(t *testing.T, importer *AsyncImporter, want string) ImportProgress {
	t.Helper()
	id, err := importer.Submit(context.Background(), "doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	progress := waitForImport(t, importer, id)
	if progress.Status != want {
		t.Fatalf("status=%s want %s progress=%#v", progress.Status, want, progress)
	}
	return progress
}

func TestBM25OptionsValidation(t *testing.T) {
	valid := DefaultBM25Options()
	tests := map[string]func(*BM25Options){
		"zero k1":         func(o *BM25Options) { o.K1 = 0 },
		"negative b":      func(o *BM25Options) { o.B = -.1 },
		"b above one":     func(o *BM25Options) { o.B = 1.1 },
		"negative weight": func(o *BM25Options) { o.TitleWeight = -1 },
		"all zero weights": func(o *BM25Options) {
			o.ContentWeight, o.TitleWeight, o.MetadataWeight = 0, 0, 0
		},
	}
	for name, mutate := range tests {
		options := valid
		mutate(&options)
		if _, err := NewInMemoryIndexWithOptions(options); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	index, err := NewInMemoryIndexWithOptions(valid)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := index.UpsertChunks(ctx, []Chunk{{ID: "x", Text: "  "}}); err == nil {
		t.Fatal("blank chunk accepted")
	}
	if err := index.addChunk(Chunk{Text: "no id"}); err == nil {
		t.Fatal("chunk without ID accepted")
	}
	if _, err := index.Search(ctx, " ,; ", 5); err == nil {
		t.Fatal("empty query accepted")
	}
}

func TestEvaluationValidation(t *testing.T) {
	index := NewInMemoryIndex()
	ctx := context.Background()
	valid := EvaluationCase{ID: "a", Query: "q", RelevantDocumentIDs: []string{"d"}}
	invalid := map[string][]EvaluationCase{
		"empty set":      nil,
		"missing ID":     {{Query: "q", RelevantDocumentIDs: []string{"d"}}},
		"duplicate ID":   {valid, valid},
		"empty query":    {{ID: "a", RelevantDocumentIDs: []string{"d"}}},
		"no targets":     {{ID: "a", Query: "q"}},
		"both targets":   {{ID: "a", Query: "q", RelevantDocumentIDs: []string{"d"}, RelevantCitationIDs: []string{"c"}}},
		"filter on base": {{ID: "a", Query: "q", RelevantDocumentIDs: []string{"d"}, Metadata: MetadataFilter{"k": "v"}}},
	}
	for name, cases := range invalid {
		var target Index = index
		if name == "filter on base" {
			target = plainIndex{index}
		}
		if _, err := Evaluate(ctx, target, cases, 3); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := Evaluate(ctx, nil, []EvaluationCase{valid}, 3); err == nil {
		t.Error("nil index accepted")
	}
	if _, err := Evaluate(ctx, index, []EvaluationCase{valid}, 0); err == nil {
		t.Error("zero K accepted")
	}
	if _, err := Evaluate(ctx, index, []EvaluationCase{{ID: "a", Query: " ,", RelevantDocumentIDs: []string{"d"}}}, 3); err == nil {
		t.Error("search error not reported")
	}

	if _, err := LoadEvaluationSet(" "); err == nil {
		t.Error("blank path accepted")
	}
	if _, err := LoadEvaluationSet(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
	bad := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(bad, []byte("{\"id\":\"a\",\"query\":\"q\",\"relevant_document_ids\":[\"d\"]}\n{broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEvaluationSet(bad); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("bad line error=%v", err)
	}
}

func TestSearchToolErrorPaths(t *testing.T) {
	ctx := context.Background()
	if _, err := SearchTool(nil).Handler(ctx, json.RawMessage(`{"query":"x"}`)); err == nil {
		t.Fatal("nil index accepted")
	}
	index := NewInMemoryIndex()
	if _, err := SearchTool(index).Handler(ctx, json.RawMessage(`{"query":`)); err == nil {
		t.Fatal("malformed input accepted")
	}
	if _, err := SearchTool(index).Handler(ctx, json.RawMessage(`{"query":" "}`)); err == nil {
		t.Fatal("empty query accepted")
	}
	plain := plainIndex{index}
	if err := plain.Add(ctx, Document{ID: "doc", Content: "plain result"}); err != nil {
		t.Fatal(err)
	}
	output, err := SearchTool(plain).Handler(ctx, json.RawMessage(`{"query":"plain"}`))
	if err != nil {
		t.Fatal(err)
	}
	var response []map[string]any
	if err := json.Unmarshal(output, &response); err != nil || len(response) != 1 || response[0]["citation_id"] == "" {
		t.Fatalf("response=%s err=%v", output, err)
	}
}

func TestArchiveGuardDetectsExternalTargetModeWithoutURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "external.docx")
	writeZip(t, path, map[string]string{
		"word/document.xml":            "<document>safe</document>",
		"word/_rels/document.xml.rels": `<Relationships><Relationship Target="payload.bin" targetmode="external"/></Relationships>`,
	})
	if _, err := fileLoaderFor(path).Load(path); !errors.Is(err, ErrExternalDocumentReference) {
		t.Fatalf("error=%v", err)
	}
	allowed := fileLoaderFor(path).Policy
	allowed.AllowExternalReferences = true
	allowed.MaxArchiveEntries = 1
	if _, err := (FileLoader{Policy: allowed}).Load(path); !errors.Is(err, ErrArchiveBomb) {
		t.Fatalf("entry count error=%v", err)
	}
}

// poisonMilvus rejects upserts containing "poison" text.
type poisonMilvus struct{ mapMilvus }

func (p poisonMilvus) Upsert(ctx context.Context, collection string, chunks []Chunk, vectors [][]float64) error {
	for _, chunk := range chunks {
		if strings.Contains(chunk.Text, "poison") {
			return errPoison
		}
	}
	return p.mapMilvus.Upsert(ctx, collection, chunks, vectors)
}

func TestAsyncImporterRestoresHybridDocumentWhenVectorWriteFails(t *testing.T) {
	store, err := NewMilvusVectorStore(poisonMilvus{mapMilvus{newMapVectorClient()}}, "docs")
	if err != nil {
		t.Fatal(err)
	}
	hybrid, err := NewHybridIndexWithVectorDatabase(testEmbedder{}, store, .5)
	if err != nil {
		t.Fatal(err)
	}
	versions := NewVersionStore()
	waitForImportStatus(t, NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "Alpha original"}}, hybrid, versions), ImportStatusCompleted)
	progress := waitForImportStatus(t, NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "Alpha poison"}}, hybrid, versions), ImportStatusFailed)
	if progress.FailedStage != ImportStageIndexing || !errors.Is(progress.Err, errPoison) {
		t.Fatalf("progress=%#v", progress)
	}
	results, err := hybrid.Search(context.Background(), "original", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Chunk.Text != "Alpha original" || results[0].VectorScore == 0 {
		t.Fatalf("previous hybrid document not restored: %#v", results)
	}
}

func TestPersistentVersionedHybridIndexSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	indexPath, versionsPath := filepath.Join(dir, "index.json"), filepath.Join(dir, "versions.json")
	ctx := context.Background()
	index, err := NewPersistentVersionedHybridIndex(indexPath, versionsPath, testEmbedder{}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Add(ctx, Document{ID: "doc", Content: "Alpha first"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(ctx, Document{ID: "doc", Content: "Alpha second"}); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Rollback(ctx, "doc", "v1"); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewPersistentVersionedHybridIndex(indexPath, versionsPath, testEmbedder{}, .5)
	if err != nil {
		t.Fatal(err)
	}
	if got := searchTexts(t, reopened, "alpha"); len(got) != 1 || got[0] != "Alpha first" {
		t.Fatalf("reopened search=%q", got)
	}
	if current, ok := reopened.CurrentVersion(ctx, "doc"); !ok || current.Version != "v1" || len(reopened.Versions(ctx, "doc")) != 2 {
		t.Fatalf("current=%#v ok=%v", current, ok)
	}
	if err := os.WriteFile(versionsPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPersistentVersionedHybridIndex(indexPath, versionsPath, testEmbedder{}, .5); err == nil {
		t.Fatal("expected corrupt catalog error")
	}
	if _, err := NewPersistentVersionedHybridIndex(indexPath, versionsPath, nil, .5); err == nil {
		t.Fatal("expected missing embedder error")
	}
}
