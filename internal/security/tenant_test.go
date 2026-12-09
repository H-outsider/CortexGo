package security

import (
	"context"
	"testing"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/knowledge"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

func TestTenantMemoryIsolation(t *testing.T) {
	s := TenantMemory{Store: memory.NewInMemory()}
	a := WithTenant(context.Background(), "a")
	if err := s.Append(a, "session", provider.Message{Role: "user", Content: "secret"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.List(WithTenant(context.Background(), "b"), "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("cross tenant data")
	}
	if err := s.Replace(a, "session", provider.Message{Role: "user", Content: "new"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List(a, "session"); len(got) != 1 || got[0].Content != "new" {
		t.Fatalf("replace = %#v", got)
	}
	for name, err := range map[string]error{
		"append":  s.Append(context.Background(), "session"),
		"replace": s.Replace(context.Background(), "session"),
	} {
		if err == nil {
			t.Errorf("%s without tenant succeeded", name)
		}
	}
	if _, err := s.List(context.Background(), "session"); err == nil {
		t.Error("list without tenant succeeded")
	}
}

func TestTenantMemoryTenantSeparatorCannotCollide(t *testing.T) {
	// Tenant "a:b" session "c" and tenant "a" session "b:c" both build the
	// legacy key "a:b:c"; the shared tenant scope must keep them apart.
	s := TenantMemory{Store: memory.NewInMemory()}
	victim := WithTenant(context.Background(), "a:b")
	if err := s.Append(victim, "c", provider.Message{Role: "user", Content: "secret"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.List(WithTenant(context.Background(), "a"), "b:c")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("tenant a read tenant a:b history: %#v", got)
	}
}

func TestTenantIndexIsolationAndMetadata(t *testing.T) {
	idx := TenantIndex{Index: knowledge.NewInMemoryIndex()}
	a := WithTenant(context.Background(), "a")
	meta := map[string]string{"tenant_id": "b"}
	if err := idx.Add(a, knowledge.Document{ID: "d", Content: "quarterly revenue numbers", Metadata: meta}); err != nil {
		t.Fatal(err)
	}
	if meta["tenant_id"] != "b" {
		t.Fatal("Add mutated the caller's metadata map")
	}
	if got, err := idx.Search(a, "revenue", 5); err != nil || len(got) == 0 {
		t.Fatalf("owner search = %v %v", got, err)
	}
	if got, err := idx.Search(WithTenant(context.Background(), "b"), "revenue", 5); err != nil || len(got) != 0 {
		t.Fatalf("caller-supplied tenant_id leaked document to tenant b: %v %v", got, err)
	}
	if err := idx.Add(context.Background(), knowledge.Document{ID: "x"}); err == nil {
		t.Fatal("Add without tenant succeeded")
	}
	if _, err := idx.Search(context.Background(), "x", 1); err == nil {
		t.Fatal("Search without tenant succeeded")
	}
	unfiltered := TenantIndex{Index: plainIndex{}}
	if _, err := unfiltered.Search(a, "x", 1); err == nil {
		t.Fatal("unfiltered index search did not fail closed")
	}
}

type plainIndex struct{}

func (plainIndex) Add(context.Context, knowledge.Document) error { return nil }
func (plainIndex) Search(context.Context, string, int) ([]knowledge.Result, error) {
	return nil, nil
}

type recordingTask struct{ seen *string }

func (recordingTask) ID() string   { return "task" }
func (recordingTask) Kind() string { return "test" }
func (r recordingTask) Execute(ctx context.Context, _ *core.Run) error {
	*r.seen = tenant.ID(ctx)
	return nil
}

func TestTenantTaskPropagatesTenant(t *testing.T) {
	var seen string
	task := TenantTask{Task: recordingTask{seen: &seen}, TenantID: "acme"}
	run := &core.Run{}
	if err := task.Execute(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if run.TenantID != "acme" || seen != "acme" || task.ID() != "task" || task.Kind() != "test" {
		t.Fatalf("run=%#v seen=%q", run, seen)
	}
}

func TestTenantVectorCountRequiresTenant(t *testing.T) {
	store := TenantVector{DB: knowledge.NewInMemoryVectorIndex()}
	a := WithTenant(context.Background(), "a")
	if err := store.Upsert(a, []knowledge.Chunk{{ID: "c", DocumentID: "d"}}, [][]float64{{1}}); err != nil {
		t.Fatal(err)
	}
	if store.Count(context.Background()) != 0 {
		t.Fatal("Count without tenant exposed global count")
	}
	if store.Count(a) == 0 {
		t.Fatal("tenant count = 0")
	}
}
