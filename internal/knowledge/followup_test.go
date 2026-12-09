package knowledge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// limitSpyIndex records the limit it was asked for. Embedding the Index
// interface hides any FilteredIndex implementation of the wrapped value.
type limitSpyIndex struct {
	Index
	limit int
}

func (s *limitSpyIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	s.limit = limit
	return s.Index.Search(ctx, query, limit)
}

func TestSearchToolCapsModelChosenLimit(t *testing.T) {
	spy := &limitSpyIndex{Index: NewInMemoryIndex()}
	if _, err := SearchTool(spy).Handler(context.Background(), json.RawMessage(`{"query":"x","limit":100000}`)); err != nil {
		t.Fatal(err)
	}
	if spy.limit != MaxSearchToolLimit {
		t.Fatalf("limit passed to index = %d, want %d", spy.limit, MaxSearchToolLimit)
	}
}

func TestSearchToolRejectsMetadataFilterOnUnfilteredIndex(t *testing.T) {
	inner := NewInMemoryIndex()
	if err := inner.Add(context.Background(), Document{ID: "secret", Content: "salary data", Metadata: map[string]string{"team": "hr"}}); err != nil {
		t.Fatal(err)
	}
	unfiltered := &limitSpyIndex{Index: inner}
	_, err := SearchTool(unfiltered).Handler(context.Background(), json.RawMessage(`{"query":"salary","metadata":{"team":"eng"}}`))
	if err == nil || !strings.Contains(err.Error(), "metadata filter") {
		t.Fatalf("expected the filter to be rejected, got err=%v", err)
	}
	// Without a filter the same index still works.
	if _, err := SearchTool(unfiltered).Handler(context.Background(), json.RawMessage(`{"query":"salary"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncImporterEvictsFinishedJobs(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	importer := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "content"}}, NewInMemoryIndex(), nil,
		WithImportJobRetention(time.Hour, 2))
	importer.now = func() time.Time { return clock }

	var ids []string
	for n := 0; n < 4; n++ {
		id, err := importer.Submit(context.Background(), "doc.txt")
		if err != nil {
			t.Fatal(err)
		}
		waitForImport(t, importer, id)
		ids = append(ids, id)
		clock = clock.Add(time.Minute)
	}
	// The next Submit prunes: only the 2 newest finished jobs survive the cap.
	last, err := importer.Submit(context.Background(), "doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	waitForImport(t, importer, last)
	for n, id := range ids {
		_, ok := importer.Progress(id)
		if want := n >= 2; ok != want {
			t.Fatalf("job %d present=%v, want %v", n, ok, want)
		}
	}

	// After the retention window every finished job is forgotten.
	clock = clock.Add(2 * time.Hour)
	next, err := importer.Submit(context.Background(), "doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range append(ids, last) {
		if _, ok := importer.Progress(id); ok {
			t.Fatalf("job %s survived the retention window", id)
		}
	}
	waitForImport(t, importer, next)
}
