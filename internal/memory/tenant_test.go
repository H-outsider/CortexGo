package memory

import (
	"context"
	"testing"

	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

func TestConversationAndFactsAreTenantScoped(t *testing.T) {
	store := NewInMemory()
	a := tenant.WithID(context.Background(), "tenant-a")
	b := tenant.WithID(context.Background(), "tenant-b")
	if err := store.Append(a, "same", provider.Message{Role: "user", Content: "a"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.List(b, "same"); len(got) != 0 {
		t.Fatalf("conversation leaked across tenants: %#v", got)
	}

	facts := NewInMemoryFactStore()
	if err := facts.Upsert(a, Fact{UserID: "user", Key: "k", Value: "a"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := facts.List(b, "user"); len(got) != 0 {
		t.Fatalf("fact leaked across tenants: %#v", got)
	}
}
