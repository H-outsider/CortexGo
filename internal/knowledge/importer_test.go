package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionStoreAndAsyncImporter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	vs := NewVersionStore()
	idx := NewInMemoryIndex()
	imp := NewAsyncImporter(fileLoaderFor(path), idx, vs)
	id, err := imp.Submit(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		p, ok := imp.Progress(id)
		if ok && (p.Status == "completed" || p.Status == "failed") {
			if p.Err != nil {
				t.Fatal(p.Err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("import timeout")
		}
		time.Sleep(time.Millisecond)
	}
	if len(vs.List(path)) != 1 {
		t.Fatal("version missing")
	}
}

type blockingLoader struct {
	started chan struct{}
	release chan struct{}
}

func (l blockingLoader) Load(path string) (Document, error) {
	close(l.started)
	<-l.release
	return Document{ID: path, Content: "loaded asynchronously"}, nil
}

func TestAsyncImporterSubmitDoesNotWaitForParsing(t *testing.T) {
	loader := blockingLoader{started: make(chan struct{}), release: make(chan struct{})}
	importer := NewAsyncImporter(loader, NewInMemoryIndex(), nil)
	started := time.Now()
	jobID, err := importer.Submit(context.Background(), "large.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("Submit blocked for %s", elapsed)
	}
	select {
	case <-loader.started:
	case <-time.After(time.Second):
		t.Fatal("parser did not start")
	}
	progress, ok := importer.Progress(jobID)
	if !ok || progress.Status != ImportStatusRunning || progress.Stage != ImportStageParsing || progress.Percent != 5 {
		t.Fatalf("parsing progress=%#v ok=%v", progress, ok)
	}
	close(loader.release)
	waitForImport(t, importer, jobID)
}

type staticLoader struct{ document Document }

func (l staticLoader) Load(string) (Document, error) { return l.document, nil }

type controlledEmbedder struct {
	started chan int
	release chan struct{}
	err     error
}

func (e *controlledEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	e.started <- len(texts)
	<-e.release
	if e.err != nil {
		return nil, e.err
	}
	vectors := make([][]float64, len(texts))
	for index := range vectors {
		vectors[index] = []float64{1, 1}
	}
	return vectors, nil
}

func TestAsyncImporterReportsEmbeddingBatchProgress(t *testing.T) {
	document := Document{ID: "large", Content: "aaaaa bbbbb ccccc"}
	chunks, err := SplitDocument(document, ChunkOptions{MaxCharacters: 6})
	if err != nil || len(chunks) < 2 {
		t.Fatalf("chunks=%#v err=%v", chunks, err)
	}
	embedder := &controlledEmbedder{started: make(chan int, len(chunks)), release: make(chan struct{}, len(chunks))}
	hybrid, err := NewHybridIndex(embedder, .5)
	if err != nil {
		t.Fatal(err)
	}
	versioned, err := NewVersionedIndex(hybrid, nil)
	if err != nil {
		t.Fatal(err)
	}
	importer := NewAsyncImporter(staticLoader{document}, versioned, nil,
		WithImportChunkOptions(ChunkOptions{MaxCharacters: 6}), WithEmbeddingBatchSize(1))
	jobID, err := importer.Submit(context.Background(), "large.pdf")
	if err != nil {
		t.Fatal(err)
	}

	for completed := 0; completed < len(chunks); completed++ {
		select {
		case size := <-embedder.started:
			if size != 1 {
				t.Fatalf("embedding batch size=%d", size)
			}
		case <-time.After(time.Second):
			t.Fatal("embedding batch did not start")
		}
		progress, ok := importer.Progress(jobID)
		if !ok || progress.Stage != ImportStageEmbedding || progress.Chunks != len(chunks) || progress.ProcessedChunks != completed {
			t.Fatalf("embedding progress=%#v ok=%v", progress, ok)
		}
		embedder.release <- struct{}{}
	}
	progress := waitForImport(t, importer, jobID)
	if progress.Status != ImportStatusCompleted || progress.Stage != ImportStageCompleted || progress.Percent != 100 || progress.ProcessedChunks != len(chunks) || progress.CompletedAt.IsZero() {
		t.Fatalf("completed progress=%#v", progress)
	}
	if versions := importer.versions.List("large"); len(versions) != 1 {
		t.Fatalf("versions=%#v", versions)
	}
}

func TestAsyncImporterReportsFailureStageAndReason(t *testing.T) {
	want := errors.New("embedding service unavailable")
	embedder := &controlledEmbedder{started: make(chan int, 1), release: make(chan struct{}, 1), err: want}
	hybrid, err := NewHybridIndex(embedder, .5)
	if err != nil {
		t.Fatal(err)
	}
	importer := NewAsyncImporter(staticLoader{Document{ID: "doc", Content: "content"}}, hybrid, nil)
	jobID, err := importer.Submit(context.Background(), "document.pdf")
	if err != nil {
		t.Fatal(err)
	}
	<-embedder.started
	embedder.release <- struct{}{}
	progress := waitForImport(t, importer, jobID)
	if progress.Status != ImportStatusFailed || progress.FailedStage != ImportStageEmbedding || !strings.Contains(progress.FailureReason, want.Error()) || !errors.Is(progress.Err, want) {
		t.Fatalf("failed progress=%#v", progress)
	}
}

func waitForImport(t *testing.T, importer *AsyncImporter, jobID string) ImportProgress {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		progress, ok := importer.Progress(jobID)
		if ok && (progress.Status == ImportStatusCompleted || progress.Status == ImportStatusFailed) {
			return progress
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("import %s did not finish", jobID)
	return ImportProgress{}
}
