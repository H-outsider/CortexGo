package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

type OCRInfo struct {
	Available bool
	Languages []string
	Missing   []string
}

// DetectOCR reports runtime OCR binaries and requested language packages.
func DetectOCR(languages ...string) OCRInfo {
	info := OCRInfo{Languages: append([]string(nil), languages...)}
	_, pdftoppm := exec.LookPath("pdftoppm")
	_, tesseract := exec.LookPath("tesseract")
	info.Available = pdftoppm == nil && tesseract == nil
	for _, lang := range languages {
		if lang == "" {
			continue
		}
		if _, err := os.Stat("/usr/share/tesseract-ocr/5/tessdata/" + lang + ".traineddata"); err != nil {
			info.Missing = append(info.Missing, lang)
		}
	}
	return info
}

type DocumentVersionStatus string

const (
	DocumentVersionCurrent    DocumentVersionStatus = "current"
	DocumentVersionHistorical DocumentVersionStatus = "historical"
)

var ErrDocumentVersionNotFound = errors.New("knowledge: document version not found")

type DocumentVersion struct {
	DocumentID string                `json:"document_id"`
	Version    string                `json:"version"`
	Hash       string                `json:"hash"`
	Status     DocumentVersionStatus `json:"status"`
	CreatedAt  time.Time             `json:"created_at"`
	Document   Document              `json:"document"`
}

type documentHistory struct {
	Current  string            `json:"current"`
	Next     int               `json:"next"`
	Versions []DocumentVersion `json:"versions"`
}

type VersionStore struct {
	mu        sync.RWMutex
	histories map[string]documentHistory
	path      string
	now       func() time.Time
}

func NewVersionStore() *VersionStore {
	return &VersionStore{histories: make(map[string]documentHistory), now: time.Now}
}

// OpenVersionStore opens a persistent document-version catalog. The catalog
// stores immutable documents and the current-version pointer; search chunks
// remain the responsibility of the wrapped Index.
func OpenVersionStore(path string) (*VersionStore, error) {
	if path == "" {
		return nil, fmt.Errorf("knowledge: version store path is required")
	}
	store := &VersionStore{histories: make(map[string]documentHistory), path: path, now: time.Now}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("knowledge: read version store: %w", err)
	}
	if err := json.Unmarshal(data, &store.histories); err != nil {
		return nil, fmt.Errorf("knowledge: decode version store: %w", err)
	}
	if store.histories == nil {
		store.histories = make(map[string]documentHistory)
	}
	return store, nil
}

func (s *VersionStore) Add(document Document) (DocumentVersion, bool) {
	version, created, _ := s.AddContext(context.Background(), document)
	return version, created
}

func (s *VersionStore) AddContext(ctx context.Context, document Document) (DocumentVersion, bool, error) {
	if err := contextError(ctx); err != nil {
		return DocumentVersion{}, false, err
	}
	if document.ID == "" {
		return DocumentVersion{}, false, fmt.Errorf("knowledge: document ID is required")
	}
	encodedDocument, err := json.Marshal(document)
	if err != nil {
		return DocumentVersion{}, false, fmt.Errorf("knowledge: hash document: %w", err)
	}
	h := sha256.Sum256(encodedDocument)
	hash := hex.EncodeToString(h[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, document.ID)
	history := s.histories[key]
	if current, ok := findDocumentVersion(history, history.Current); ok && current.Hash == hash {
		return cloneDocumentVersion(current), false, nil
	}
	previous := cloneDocumentHistory(history)
	_, existed := s.histories[key]
	for index := range history.Versions {
		history.Versions[index].Status = DocumentVersionHistorical
	}
	history.Next++
	version := DocumentVersion{
		DocumentID: document.ID, Version: fmt.Sprintf("v%d", history.Next), Hash: hash,
		Status: DocumentVersionCurrent, CreatedAt: s.currentTime(), Document: cloneDocument(document),
	}
	history.Current = version.Version
	history.Versions = append(history.Versions, version)
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		if existed {
			s.histories[key] = previous
		} else {
			delete(s.histories, key)
		}
		return DocumentVersion{}, false, err
	}
	return cloneDocumentVersion(version), true, nil
}

func (s *VersionStore) List(documentID string) []DocumentVersion {
	return s.ListContext(context.Background(), documentID)
}

func (s *VersionStore) ListContext(ctx context.Context, documentID string) []DocumentVersion {
	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.histories[tenant.ScopeID(ctx, documentID)]
	return cloneDocumentVersions(history.Versions)
}

func (s *VersionStore) Current(ctx context.Context, documentID string) (DocumentVersion, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.histories[tenant.ScopeID(ctx, documentID)]
	version, ok := findDocumentVersion(history, history.Current)
	return cloneDocumentVersion(version), ok
}

func (s *VersionStore) Get(ctx context.Context, documentID, versionID string) (DocumentVersion, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	version, ok := findDocumentVersion(s.histories[tenant.ScopeID(ctx, documentID)], versionID)
	return cloneDocumentVersion(version), ok
}

func (s *VersionStore) Rollback(ctx context.Context, documentID, versionID string) (DocumentVersion, error) {
	if err := contextError(ctx); err != nil {
		return DocumentVersion{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	history := s.histories[key]
	if _, ok := findDocumentVersion(history, versionID); !ok {
		return DocumentVersion{}, fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	previous := cloneDocumentHistory(history)
	history.Current = versionID
	for index := range history.Versions {
		if history.Versions[index].Version == versionID {
			history.Versions[index].Status = DocumentVersionCurrent
		} else {
			history.Versions[index].Status = DocumentVersionHistorical
		}
	}
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		s.histories[key] = previous
		return DocumentVersion{}, err
	}
	version, _ := findDocumentVersion(history, versionID)
	return cloneDocumentVersion(version), nil
}

func (s *VersionStore) DeleteVersion(ctx context.Context, documentID, versionID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	history := s.histories[key]
	index := -1
	for n := range history.Versions {
		if history.Versions[n].Version == versionID {
			index = n
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	previous := cloneDocumentHistory(history)
	history.Versions = append(history.Versions[:index:index], history.Versions[index+1:]...)
	if history.Current == versionID {
		history.Current = ""
		if len(history.Versions) > 0 {
			history.Current = history.Versions[len(history.Versions)-1].Version
		}
	}
	for n := range history.Versions {
		if history.Versions[n].Version == history.Current {
			history.Versions[n].Status = DocumentVersionCurrent
		} else {
			history.Versions[n].Status = DocumentVersionHistorical
		}
	}
	// Keep the monotonic Next counter even when every version was deleted, so
	// a future version never reuses an identifier that may exist in audit logs.
	s.histories[key] = history
	if err := s.persistLocked(); err != nil {
		s.histories[key] = previous
		return err
	}
	return nil
}

func (s *VersionStore) DeleteDocument(ctx context.Context, documentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant.ScopeID(ctx, documentID)
	previous, exists := s.histories[key]
	delete(s.histories, key)
	if err := s.persistLocked(); err != nil {
		if exists {
			s.histories[key] = previous
		}
		return err
	}
	return nil
}

func (s *VersionStore) currentTime() time.Time {
	if s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *VersionStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.histories, "", "  ")
	if err != nil {
		return fmt.Errorf("knowledge: encode version store: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("knowledge: create version store directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".document-versions-*")
	if err != nil {
		return fmt.Errorf("knowledge: create version store temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: write version store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("knowledge: sync version store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("knowledge: close version store: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("knowledge: commit version store: %w", err)
	}
	if directory, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func findDocumentVersion(history documentHistory, versionID string) (DocumentVersion, bool) {
	for _, version := range history.Versions {
		if version.Version == versionID {
			return version, true
		}
	}
	return DocumentVersion{}, false
}

func cloneDocument(document Document) Document {
	document.Metadata = cloneMetadata(document.Metadata)
	document.Pages = append([]DocumentPage(nil), document.Pages...)
	return document
}

func cloneDocumentVersion(version DocumentVersion) DocumentVersion {
	version.Document = cloneDocument(version.Document)
	return version
}

func cloneDocumentVersions(versions []DocumentVersion) []DocumentVersion {
	cloned := make([]DocumentVersion, len(versions))
	for index := range versions {
		cloned[index] = cloneDocumentVersion(versions[index])
	}
	return cloned
}

func cloneDocumentHistory(history documentHistory) documentHistory {
	history.Versions = cloneDocumentVersions(history.Versions)
	return history
}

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

func (i *AsyncImporter) update(id string, fn func(*ImportProgress)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	p := i.jobs[id]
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
