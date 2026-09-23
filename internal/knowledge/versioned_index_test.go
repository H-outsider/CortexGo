package knowledge

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

func TestVersionStoreTracksCurrentRollbackDeleteAndTenantIsolation(t *testing.T) {
	store := NewVersionStore()
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	store.now = func() time.Time { return now }
	a := tenant.WithID(context.Background(), "tenant-a")
	b := tenant.WithID(context.Background(), "tenant-b")

	v1, created, err := store.AddContext(a, Document{ID: "guide", Title: "Guide", Content: "old", Metadata: map[string]string{"team": "a"}})
	if err != nil || !created || v1.Version != "v1" || v1.Status != DocumentVersionCurrent || v1.CreatedAt != now {
		t.Fatalf("v1=%#v created=%v err=%v", v1, created, err)
	}
	now = now.Add(time.Minute)
	v2, created, err := store.AddContext(a, Document{ID: "guide", Title: "Guide", Content: "new", Metadata: map[string]string{"team": "a"}})
	if err != nil || !created || v2.Version != "v2" {
		t.Fatalf("v2=%#v created=%v err=%v", v2, created, err)
	}
	versions := store.ListContext(a, "guide")
	if len(versions) != 2 || versions[0].Status != DocumentVersionHistorical || versions[1].Status != DocumentVersionCurrent {
		t.Fatalf("versions=%#v", versions)
	}

	current, err := store.Rollback(a, "guide", "v1")
	if err != nil || current.Version != "v1" || current.Status != DocumentVersionCurrent {
		t.Fatalf("rollback=%#v err=%v", current, err)
	}
	if err := store.DeleteVersion(a, "guide", "v1"); err != nil {
		t.Fatal(err)
	}
	current, ok := store.Current(a, "guide")
	if !ok || current.Version != "v2" || current.Status != DocumentVersionCurrent {
		t.Fatalf("fallback current=%#v ok=%v", current, ok)
	}
	if err := store.DeleteVersion(a, "guide", "v2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Current(a, "guide"); ok || len(store.ListContext(a, "guide")) != 0 {
		t.Fatal("all versions should be deleted")
	}
	v3, created, err := store.AddContext(a, Document{ID: "guide", Content: "third"})
	if err != nil || !created || v3.Version != "v3" {
		t.Fatalf("version IDs must remain monotonic: %#v created=%v err=%v", v3, created, err)
	}

	other, created, err := store.AddContext(b, Document{ID: "guide", Content: "tenant-b"})
	if err != nil || !created || other.Version != "v1" {
		t.Fatalf("tenant-b version=%#v created=%v err=%v", other, created, err)
	}
	if len(store.ListContext(a, "guide")) != 1 || len(store.ListContext(b, "guide")) != 1 {
		t.Fatal("document versions leaked across tenants")
	}
}

func TestVersionStorePersistsCurrentPointerAndHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "versions.json")
	store, err := OpenVersionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := store.AddContext(ctx, Document{ID: "doc", Content: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AddContext(ctx, Document{ID: "doc", Content: "two"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rollback(ctx, "doc", "v1"); err != nil {
		t.Fatal(err)
	}

	reloaded, err := OpenVersionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	current, ok := reloaded.Current(ctx, "doc")
	versions := reloaded.ListContext(ctx, "doc")
	if !ok || current.Version != "v1" || len(versions) != 2 || versions[0].Status != DocumentVersionCurrent || versions[1].Status != DocumentVersionHistorical {
		t.Fatalf("current=%#v ok=%v versions=%#v", current, ok, versions)
	}
}

func TestVersionedIndexRollbackAndDeleteSwitchSearchableVersion(t *testing.T) {
	index, err := NewVersionedIndex(NewInMemoryIndex(), NewVersionStore())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := index.Add(ctx, Document{ID: "doc", Content: "legacy rollback phrase"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(ctx, Document{ID: "doc", Content: "modern current phrase"}); err != nil {
		t.Fatal(err)
	}
	if results, _ := index.Search(ctx, "legacy", 10); len(results) != 0 {
		t.Fatalf("historical content remained searchable: %#v", results)
	}
	if _, err := index.Rollback(ctx, "doc", "v1"); err != nil {
		t.Fatal(err)
	}
	if results, _ := index.Search(ctx, "legacy", 10); len(results) != 1 {
		t.Fatalf("rolled back content not searchable: %#v", results)
	}
	if results, _ := index.Search(ctx, "modern", 10); len(results) != 0 {
		t.Fatalf("rolled-forward content remained searchable: %#v", results)
	}

	// Deleting the current v1 automatically promotes the remaining v2 and
	// switches the underlying chunks to match the new pointer.
	if err := index.DeleteVersion(ctx, "doc", "v1"); err != nil {
		t.Fatal(err)
	}
	current, ok := index.CurrentVersion(ctx, "doc")
	if !ok || current.Version != "v2" {
		t.Fatalf("current=%#v ok=%v", current, ok)
	}
	if results, _ := index.Search(ctx, "modern", 10); len(results) != 1 {
		t.Fatalf("fallback content not searchable: %#v", results)
	}
	if err := index.DeleteVersion(ctx, "doc", "v2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := index.CurrentVersion(ctx, "doc"); ok {
		t.Fatal("current pointer should be empty after deleting the final version")
	}
	if results, _ := index.Search(ctx, "modern", 10); len(results) != 0 {
		t.Fatalf("deleted final version remained searchable: %#v", results)
	}
	if err := index.DeleteVersion(ctx, "doc", "missing"); !errors.Is(err, ErrDocumentVersionNotFound) {
		t.Fatalf("missing version error=%v", err)
	}
}

func TestDocumentMetadataChangeCreatesVersionAndReturnedDataIsCloned(t *testing.T) {
	store := NewVersionStore()
	ctx := context.Background()
	if _, _, err := store.AddContext(ctx, Document{ID: "doc", Content: "same", Metadata: map[string]string{"team": "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.AddContext(ctx, Document{ID: "doc", Content: "same", Metadata: map[string]string{"team": "b"}}); err != nil || !created {
		t.Fatalf("metadata change created=%v err=%v", created, err)
	}
	versions := store.ListContext(ctx, "doc")
	versions[0].Document.Metadata["team"] = "mutated"
	if got := store.ListContext(ctx, "doc")[0].Document.Metadata["team"]; got != "a" {
		t.Fatalf("stored metadata was mutated: %q", got)
	}
}
