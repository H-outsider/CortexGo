package knowledge

import (
	"context"
	"testing"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

func TestIndexIsTenantScoped(t *testing.T) {
	index := NewInMemoryIndex()
	a := tenant.WithID(context.Background(), "tenant-a")
	b := tenant.WithID(context.Background(), "tenant-b")
	if err := index.Add(a, Document{ID: "same", Content: "secret alpha"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := index.Search(b, "secret", 10); len(got) != 0 {
		t.Fatalf("knowledge leaked across tenants: %#v", got)
	}
	if got, _ := index.Search(a, "secret", 10); len(got) != 1 || got[0].Chunk.TenantID != "tenant-a" {
		t.Fatalf("tenant knowledge missing: %#v", got)
	}
}
