package knowledge

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ImportStatusQueued    = "queued"
	ImportStatusRunning   = "running"
	ImportStatusCompleted = "completed"
	ImportStatusFailed    = "failed"

	ImportStageQueued    = "queued"
	ImportStageParsing   = "parsing"
	ImportStageSplitting = "splitting"
	ImportStageEmbedding = "embedding"
	ImportStageIndexing  = "indexing"
	ImportStageCompleted = "completed"
)

type ImportProgress struct {
	ID              string    `json:"id"`
	DocumentID      string    `json:"document_id"`
	Status          string    `json:"status"`
	Stage           string    `json:"stage"`
	Chunks          int       `json:"chunks"`
	ProcessedChunks int       `json:"processed_chunks"`
	Percent         int       `json:"percent"`
	FailureReason   string    `json:"failure_reason,omitempty"`
	FailedStage     string    `json:"failed_stage,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	StartedAt       time.Time `json:"started_at,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
	CompletedAt     time.Time `json:"completed_at,omitempty"`
	Err             error     `json:"-"`
}

type AsyncImporterOption func(*AsyncImporter)

func WithImportChunkOptions(options ChunkOptions) AsyncImporterOption {
	return func(importer *AsyncImporter) { importer.chunkOptions = options }
}

// Defaults for how long finished import jobs stay queryable via Progress.
const (
	DefaultImportJobRetention    = time.Hour
	DefaultMaxFinishedImportJobs = 1000
)

// WithImportJobRetention bounds the memory used by finished (completed or
// failed) jobs: they are forgotten after ttl, and only the newest maxFinished
// are kept. Queued and running jobs are never evicted. Non-positive values
// keep the corresponding default.
func WithImportJobRetention(ttl time.Duration, maxFinished int) AsyncImporterOption {
	return func(importer *AsyncImporter) {
		if ttl > 0 {
			importer.jobRetention = ttl
		}
		if maxFinished > 0 {
			importer.maxFinishedJobs = maxFinished
		}
	}
}

func WithEmbeddingBatchSize(size int) AsyncImporterOption {
	return func(importer *AsyncImporter) {
		if size > 0 {
			importer.embeddingBatchSize = size
		}
	}
}

type AsyncImporter struct {
	loader             Loader
	index              Index
	versions           *VersionStore
	hybrid             *HybridIndex
	versioned          *VersionedIndex
	chunkOptions       ChunkOptions
	embeddingBatchSize int
	now                func() time.Time
	jobSequence        atomic.Uint64
	mu                 sync.RWMutex
	jobs               map[string]ImportProgress
	jobRetention       time.Duration
	maxFinishedJobs    int
}

func NewAsyncImporter(loader Loader, index Index, versions *VersionStore, options ...AsyncImporterOption) *AsyncImporter {
	if versioned, ok := index.(*VersionedIndex); ok {
		// A VersionedIndex owns the authoritative catalog; using a different
		// store here would let searchable content and the current pointer diverge.
		versions = versioned.versions
	} else if versions == nil {
		versions = NewVersionStore()
	}
	importer := &AsyncImporter{
		loader: loader, index: index, versions: versions, embeddingBatchSize: 32,
		now: time.Now, jobs: make(map[string]ImportProgress),
		jobRetention: DefaultImportJobRetention, maxFinishedJobs: DefaultMaxFinishedImportJobs,
	}
	if hybrid, ok := index.(*HybridIndex); ok {
		importer.hybrid = hybrid
	} else if versioned, ok := index.(*VersionedIndex); ok {
		importer.versioned = versioned
		if hybrid, ok := versioned.index.(*HybridIndex); ok {
			importer.hybrid = hybrid
		}
	}
	for _, option := range options {
		if option != nil {
			option(importer)
		}
	}
	return importer
}

func (i *AsyncImporter) Submit(ctx context.Context, path string) (string, error) {
	if i.loader == nil || i.index == nil {
		return "", fmt.Errorf("knowledge: importer dependencies are required")
	}
	if err := contextError(ctx); err != nil {
		return "", err
	}
	// The sequence keeps IDs unique when the wall clock has coarse
	// resolution and several jobs are submitted within one tick.
	id := fmt.Sprintf("job-%d-%d", time.Now().UnixNano(), i.jobSequence.Add(1))
	now := i.currentTime()
	i.mu.Lock()
	i.pruneJobsLocked(now)
	i.jobs[id] = ImportProgress{
		ID: id, DocumentID: path, Status: ImportStatusQueued, Stage: ImportStageQueued,
		CreatedAt: now, UpdatedAt: now,
	}
	i.mu.Unlock()
	go i.run(context.WithoutCancel(ctx), id, path)
	return id, nil
}

func (i *AsyncImporter) run(ctx context.Context, id, path string) {
	stage := ImportStageParsing
	versionedLocked := false
	defer func() {
		if versionedLocked {
			i.versioned.mu.Unlock()
		}
		if recovered := recover(); recovered != nil {
			i.fail(id, stage, fmt.Errorf("knowledge: import panic: %v", recovered))
		}
	}()
	i.setStage(id, stage, 5, func(progress *ImportProgress) { progress.StartedAt = i.currentTime() })
	var document Document
	var err error
	if loader, ok := i.loader.(ContextLoader); ok {
		document, err = loader.LoadContext(ctx, path)
	} else {
		document, err = i.loader.Load(path)
	}
	if err != nil {
		i.fail(id, stage, err)
		return
	}
	i.update(id, func(progress *ImportProgress) { progress.DocumentID = document.ID })

	stage = ImportStageSplitting
	i.setStage(id, stage, 20, nil)
	chunks, err := SplitDocument(document, i.chunkOptions)
	if err != nil {
		i.fail(id, stage, err)
		return
	}
	i.update(id, func(progress *ImportProgress) { progress.Chunks = len(chunks) })

	var vectors [][]float64
	stage = ImportStageEmbedding
	i.setStage(id, stage, 25, nil)
	if i.hybrid != nil {
		vectors, err = i.embedChunks(ctx, id, chunks)
		if err != nil {
			i.fail(id, stage, err)
			return
		}
	} else {
		i.update(id, func(progress *ImportProgress) {
			progress.ProcessedChunks = len(chunks)
			progress.Percent = 70
		})
	}

	stage = ImportStageIndexing
	i.setStage(id, stage, 75, nil)
	if i.versioned != nil {
		i.versioned.mu.Lock()
		versionedLocked = true
	}
	unlockVersioned := func() {
		if versionedLocked {
			i.versioned.mu.Unlock()
			versionedLocked = false
		}
	}
	previous, hadPrevious := i.versions.Current(ctx, document.ID)
	if i.hybrid != nil {
		err = i.indexHybridChunks(ctx, document, chunks, vectors)
	} else {
		err = i.replaceIndexedDocument(ctx, document)
	}
	if err != nil {
		if i.hybrid == nil {
			if hadPrevious {
				_ = i.restoreIndexedDocument(ctx, previous.Document)
			} else {
				_ = i.removeIndexedDocument(ctx, document.ID)
			}
		}
		unlockVersioned()
		i.fail(id, stage, err)
		return
	}
	i.update(id, func(progress *ImportProgress) {
		progress.ProcessedChunks = len(chunks)
		progress.Percent = 95
	})
	if _, _, err = i.versions.AddContext(ctx, document); err != nil {
		if hadPrevious {
			_ = i.restoreIndexedDocument(ctx, previous.Document)
		} else {
			_ = i.removeIndexedDocument(ctx, document.ID)
		}
		unlockVersioned()
		i.fail(id, stage, err)
		return
	}
	unlockVersioned()
	i.update(id, func(progress *ImportProgress) {
		progress.Status = ImportStatusCompleted
		progress.Stage = ImportStageCompleted
		progress.Percent = 100
		progress.ProcessedChunks = len(chunks)
		progress.CompletedAt = i.currentTime()
		progress.UpdatedAt = progress.CompletedAt
	})
}

// searchIndex returns the index that holds searchable chunks. When the
// importer wraps a VersionedIndex, run already holds the wrapper's mutex and
// owns the version catalog itself, so it must write to the inner index:
// calling back into VersionedIndex would self-deadlock.
func (i *AsyncImporter) searchIndex() Index {
	if i.versioned != nil {
		return i.versioned.index
	}
	return i.index
}

func (i *AsyncImporter) replaceIndexedDocument(ctx context.Context, document Document) error {
	if err := i.removeIndexedDocument(ctx, document.ID); err != nil {
		return err
	}
	return i.searchIndex().Add(ctx, document)
}

func (i *AsyncImporter) restoreIndexedDocument(ctx context.Context, document Document) error {
	if i.hybrid != nil {
		return i.hybrid.Add(ctx, document)
	}
	return i.replaceIndexedDocument(ctx, document)
}

func (i *AsyncImporter) removeIndexedDocument(ctx context.Context, documentID string) error {
	if i.hybrid != nil {
		return i.hybrid.RemoveDocument(ctx, documentID)
	}
	if remover, ok := i.searchIndex().(DocumentRemover); ok {
		return remover.RemoveDocument(ctx, documentID)
	}
	return nil
}

func (i *AsyncImporter) embedChunks(ctx context.Context, id string, chunks []Chunk) ([][]float64, error) {
	vectors := make([][]float64, 0, len(chunks))
	batchSize := i.embeddingBatchSize
	if batchSize <= 0 {
		batchSize = 32
	}
	for start := 0; start < len(chunks); start += batchSize {
		end := start + batchSize
		if end > len(chunks) {
			end = len(chunks)
		}
		texts := make([]string, end-start)
		for index := start; index < end; index++ {
			texts[index-start] = chunks[index].Text
		}
		batch, err := i.hybrid.embedder.Embed(ctx, texts)
		if err != nil {
			return nil, fmt.Errorf("knowledge: embed chunks %d-%d: %w", start, end-1, err)
		}
		if len(batch) != len(texts) {
			return nil, fmt.Errorf("knowledge: embedding model returned %d vectors for %d chunks", len(batch), len(texts))
		}
		vectors = append(vectors, batch...)
		processed := end
		i.update(id, func(progress *ImportProgress) {
			progress.ProcessedChunks = processed
			if len(chunks) > 0 {
				progress.Percent = 25 + 45*processed/len(chunks)
			}
		})
	}
	return vectors, nil
}

func (i *AsyncImporter) indexHybridChunks(ctx context.Context, document Document, chunks []Chunk, vectors [][]float64) error {
	previous, hadPrevious := i.versions.Current(ctx, document.ID)
	if err := i.hybrid.RemoveDocument(ctx, document.ID); err != nil {
		return err
	}
	restore := func() {
		_ = i.hybrid.RemoveDocument(ctx, document.ID)
		if hadPrevious {
			_ = i.hybrid.Add(ctx, previous.Document)
		}
	}
	if err := i.hybrid.vector.Upsert(ctx, chunks, vectors); err != nil {
		restore()
		return fmt.Errorf("knowledge: index vectors: %w", err)
	}
	if err := i.hybrid.lexical.UpsertChunks(ctx, chunks); err != nil {
		restore()
		return fmt.Errorf("knowledge: index lexical chunks: %w", err)
	}
	return nil
}

func (i *AsyncImporter) setStage(id, stage string, percent int, mutate func(*ImportProgress)) {
	i.update(id, func(progress *ImportProgress) {
		progress.Status = ImportStatusRunning
		progress.Stage = stage
		progress.Percent = percent
		if mutate != nil {
			mutate(progress)
		}
	})
}

func (i *AsyncImporter) fail(id, stage string, err error) {
	i.update(id, func(progress *ImportProgress) {
		progress.Status = ImportStatusFailed
		progress.FailedStage = stage
		progress.FailureReason = err.Error()
		progress.Err = err
		progress.CompletedAt = i.currentTime()
		progress.UpdatedAt = progress.CompletedAt
	})
}

func (i *AsyncImporter) currentTime() time.Time {
	if i.now == nil {
		return time.Now().UTC()
	}
	return i.now().UTC()
}

// pruneJobsLocked drops finished jobs older than the retention window, then
// the oldest finished jobs beyond maxFinishedJobs. Caller must hold i.mu.
func (i *AsyncImporter) pruneJobsLocked(now time.Time) {
	finished := make([]ImportProgress, 0)
	for id, job := range i.jobs {
		if job.Status != ImportStatusCompleted && job.Status != ImportStatusFailed {
			continue
		}
		if i.jobRetention > 0 && now.Sub(job.UpdatedAt) > i.jobRetention {
			delete(i.jobs, id)
			continue
		}
		finished = append(finished, job)
	}
	if i.maxFinishedJobs <= 0 || len(finished) <= i.maxFinishedJobs {
		return
	}
	sort.Slice(finished, func(a, b int) bool {
		if finished[a].UpdatedAt.Equal(finished[b].UpdatedAt) {
			return finished[a].ID < finished[b].ID
		}
		return finished[a].UpdatedAt.Before(finished[b].UpdatedAt)
	})
	for _, job := range finished[:len(finished)-i.maxFinishedJobs] {
		delete(i.jobs, job.ID)
	}
}

func (i *AsyncImporter) update(id string, fn func(*ImportProgress)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	p, ok := i.jobs[id]
	if !ok {
		return
	}
	fn(&p)
	p.UpdatedAt = i.currentTime()
	i.jobs[id] = p
}

func (i *AsyncImporter) Progress(id string) (ImportProgress, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	p, ok := i.jobs[id]
	return p, ok
}
