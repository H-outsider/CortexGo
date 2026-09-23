package knowledge

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var ErrDocumentRemovalUnsupported = errors.New("knowledge: index does not support document removal")

// VersionedIndex keeps document history and the searchable current version in
// sync. Mutations are serialized so rollback and version deletion cannot race
// with another update through the same wrapper.
type VersionedIndex struct {
	mu       sync.Mutex
	index    Index
	versions *VersionStore
}

func NewVersionedIndex(index Index, versions *VersionStore) (*VersionedIndex, error) {
	if index == nil {
		return nil, fmt.Errorf("knowledge: index is required")
	}
	if _, ok := index.(DocumentRemover); !ok {
		return nil, ErrDocumentRemovalUnsupported
	}
	if versions == nil {
		versions = NewVersionStore()
	}
	return &VersionedIndex{index: index, versions: versions}, nil
}

func (i *VersionedIndex) Add(ctx context.Context, document Document) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	previous, hadPrevious := i.versions.Current(ctx, document.ID)
	if err := i.replaceIndexedDocument(ctx, document); err != nil {
		if hadPrevious {
			_ = i.replaceIndexedDocument(ctx, previous.Document)
		}
		return err
	}
	if _, _, err := i.versions.AddContext(ctx, document); err != nil {
		if hadPrevious {
			_ = i.replaceIndexedDocument(ctx, previous.Document)
		} else {
			_ = i.removeIndexedDocument(ctx, document.ID)
		}
		return err
	}
	return nil
}

func (i *VersionedIndex) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	return i.index.Search(ctx, query, limit)
}

func (i *VersionedIndex) SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error) {
	if filtered, ok := i.index.(FilteredIndex); ok {
		return filtered.SearchWithFilter(ctx, query, limit, filter)
	}
	if len(filter) > 0 {
		return nil, fmt.Errorf("knowledge: index does not support metadata filters")
	}
	return i.index.Search(ctx, query, limit)
}

func (i *VersionedIndex) Versions(ctx context.Context, documentID string) []DocumentVersion {
	return i.versions.ListContext(ctx, documentID)
}

func (i *VersionedIndex) CurrentVersion(ctx context.Context, documentID string) (DocumentVersion, bool) {
	return i.versions.Current(ctx, documentID)
}

func (i *VersionedIndex) Rollback(ctx context.Context, documentID, versionID string) (DocumentVersion, error) {
	if err := contextError(ctx); err != nil {
		return DocumentVersion{}, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	target, ok := i.versions.Get(ctx, documentID, versionID)
	if !ok {
		return DocumentVersion{}, fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	previous, hadPrevious := i.versions.Current(ctx, documentID)
	if err := i.replaceIndexedDocument(ctx, target.Document); err != nil {
		if hadPrevious {
			_ = i.replaceIndexedDocument(ctx, previous.Document)
		}
		return DocumentVersion{}, err
	}
	current, err := i.versions.Rollback(ctx, documentID, versionID)
	if err != nil {
		if hadPrevious {
			_ = i.replaceIndexedDocument(ctx, previous.Document)
		}
		return DocumentVersion{}, err
	}
	return current, nil
}

func (i *VersionedIndex) DeleteVersion(ctx context.Context, documentID, versionID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	versions := i.versions.ListContext(ctx, documentID)
	var target DocumentVersion
	found := false
	for _, version := range versions {
		if version.Version == versionID {
			target, found = version, true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: %s@%s", ErrDocumentVersionNotFound, documentID, versionID)
	}
	current, hasCurrent := i.versions.Current(ctx, documentID)
	if target.Status != DocumentVersionCurrent {
		return i.versions.DeleteVersion(ctx, documentID, versionID)
	}

	var fallback DocumentVersion
	hasFallback := false
	for _, version := range versions {
		if version.Version != versionID {
			fallback, hasFallback = version, true
		}
	}
	var err error
	if hasFallback {
		err = i.replaceIndexedDocument(ctx, fallback.Document)
	} else {
		err = i.removeIndexedDocument(ctx, documentID)
	}
	if err != nil {
		return err
	}
	if err := i.versions.DeleteVersion(ctx, documentID, versionID); err != nil {
		if hasCurrent {
			_ = i.replaceIndexedDocument(ctx, current.Document)
		}
		return err
	}
	return nil
}

func (i *VersionedIndex) RemoveDocument(ctx context.Context, documentID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	previous, hadPrevious := i.versions.Current(ctx, documentID)
	if err := i.removeIndexedDocument(ctx, documentID); err != nil {
		return err
	}
	if err := i.versions.DeleteDocument(ctx, documentID); err != nil {
		if hadPrevious {
			_ = i.replaceIndexedDocument(ctx, previous.Document)
		}
		return err
	}
	return nil
}

func (i *VersionedIndex) replaceIndexedDocument(ctx context.Context, document Document) error {
	if remover, ok := i.index.(DocumentRemover); ok {
		if err := remover.RemoveDocument(ctx, document.ID); err != nil {
			return err
		}
	}
	return i.index.Add(ctx, document)
}

func (i *VersionedIndex) removeIndexedDocument(ctx context.Context, documentID string) error {
	remover, ok := i.index.(DocumentRemover)
	if !ok {
		return ErrDocumentRemovalUnsupported
	}
	return remover.RemoveDocument(ctx, documentID)
}

var _ Index = (*VersionedIndex)(nil)
var _ FilteredIndex = (*VersionedIndex)(nil)
var _ DocumentRemover = (*VersionedIndex)(nil)
