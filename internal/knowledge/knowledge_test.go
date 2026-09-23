package knowledge

import (
	"context"
	"testing"
)

func TestSplitDocumentPreservesUnicodeAndMetadata(t *testing.T) {
	chunks, err := SplitDocument(Document{ID: "doc-1", Title: "指南", Source: "guide.md", Content: "第一段内容。第二段内容，包含中文。", Metadata: map[string]string{"team": "core"}}, ChunkOptions{MaxCharacters: 10, Overlap: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 || chunks[0].ID != "doc-1:0" || chunks[0].Metadata["team"] != "core" || chunks[0].Source != "guide.md" {
		t.Fatalf("unexpected chunks: %#v", chunks)
	}
}

func TestSplitDocumentPreservesPageCitations(t *testing.T) {
	chunks, err := SplitDocument(Document{
		ID: "manual", Source: "manual.pdf",
		Pages: []DocumentPage{{Number: 1, Content: "first page"}, {Number: 3, Content: "third page"}},
	}, ChunkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || chunks[0].Page != 1 || chunks[1].Page != 3 || chunks[1].Ordinal != 1 {
		t.Fatalf("page chunks=%#v", chunks)
	}
	first := CitationForChunk(chunks[0])
	second := CitationForChunk(chunks[1])
	if first.ID == "" || first.ID == second.ID || first.Source != "manual.pdf" || first.Page != 1 || first.ChunkOrdinal != 0 {
		t.Fatalf("citations=%#v %#v", first, second)
	}
	if again := CitationForChunk(chunks[0]); again.ID != first.ID {
		t.Fatalf("citation ID is not stable: %q != %q", again.ID, first.ID)
	}
}

func TestInMemoryIndexSearchesAndRanksChunks(t *testing.T) {
	index := NewInMemoryIndex()
	if err := index.Add(context.Background(), Document{ID: "doc", Content: "Go 服务支持重试和超时。"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "other", Content: "这是一段无关内容。"}); err != nil {
		t.Fatal(err)
	}
	results, err := index.Search(context.Background(), "服务 重试", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Chunk.DocumentID != "doc" || results[0].Score <= 0 {
		t.Fatalf("unexpected results: %#v", results)
	}
	results[0].Chunk.Metadata = map[string]string{"mutated": "yes"}
	results, _ = index.Search(context.Background(), "服务", 5)
	if _, ok := results[0].Chunk.Metadata["mutated"]; ok {
		t.Fatal("index metadata was not cloned")
	}
}

func TestIndexHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := NewInMemoryIndex().Add(ctx, Document{ID: "doc", Content: "text"}); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestIndexMetadataFilterAndIncrementalUpdate(t *testing.T) {
	index := NewInMemoryIndex()
	ctx := context.Background()
	if err := index.Add(ctx, Document{ID: "doc", Content: "old text", Metadata: map[string]string{"team": "a"}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(ctx, Document{ID: "doc", Content: "new text", Metadata: map[string]string{"team": "b"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := index.SearchWithFilter(ctx, "old", 5, nil); len(got) != 0 {
		t.Fatalf("stale chunks: %#v", got)
	}
	got, err := index.SearchWithFilter(ctx, "new", 5, MetadataFilter{"team": "b"})
	if err != nil || len(got) != 1 {
		t.Fatalf("got=%#v err=%v", got, err)
	}
	if got, _ := index.SearchWithFilter(ctx, "new", 5, MetadataFilter{"team": "a"}); len(got) != 0 {
		t.Fatalf("filter mismatch: %#v", got)
	}
}

func TestBM25UsesCorpusIDF(t *testing.T) {
	index := NewInMemoryIndex()
	for _, document := range []Document{
		{ID: "one", Content: "common rare"},
		{ID: "two", Content: "common other"},
		{ID: "three", Content: "common another"},
	} {
		if err := index.Add(context.Background(), document); err != nil {
			t.Fatal(err)
		}
	}
	rare, err := index.Search(context.Background(), "rare", 3)
	if err != nil || len(rare) != 1 {
		t.Fatalf("rare=%#v err=%v", rare, err)
	}
	common, err := index.Search(context.Background(), "common", 3)
	if err != nil || len(common) != 3 {
		t.Fatalf("common=%#v err=%v", common, err)
	}
	if rare[0].LexicalScore <= common[0].LexicalScore || rare[0].Score != rare[0].LexicalScore {
		t.Fatalf("IDF was not reflected: rare=%#v common=%#v", rare[0], common[0])
	}
}

func TestBM25FieldWeightsTitleAndMetadata(t *testing.T) {
	options := DefaultBM25Options()
	options.TitleWeight = 4
	options.MetadataWeight = 4
	index, err := NewInMemoryIndexWithOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	documents := []Document{
		{ID: "title", Title: "needle", Content: "filler"},
		{ID: "metadata", Content: "filler", Metadata: map[string]string{"topic": "tagged"}},
		{ID: "content-title", Content: "needle"},
		{ID: "content-metadata", Content: "tagged"},
	}
	for _, document := range documents {
		if err := index.Add(context.Background(), document); err != nil {
			t.Fatal(err)
		}
	}
	title, err := index.Search(context.Background(), "needle", 4)
	if err != nil || len(title) < 2 || title[0].Chunk.DocumentID != "title" {
		t.Fatalf("title weighting results=%#v err=%v", title, err)
	}
	metadata, err := index.Search(context.Background(), "tagged", 4)
	if err != nil || len(metadata) < 2 || metadata[0].Chunk.DocumentID != "metadata" {
		t.Fatalf("metadata weighting results=%#v err=%v", metadata, err)
	}
}
