package tenant

import (
	"context"
	"testing"
)

func TestWithIDAndID(t *testing.T) {
	ctx := WithID(context.Background(), "acme")
	if got := ID(ctx); got != "acme" {
		t.Fatalf("ID = %q", got)
	}
	if got := ID(WithID(ctx, "other")); got != "other" {
		t.Fatalf("inner tenant should override outer: %q", got)
	}
	if got := ID(ctx); got != "acme" {
		t.Fatalf("parent context changed: %q", got)
	}
	if got := ID(context.Background()); got != "" {
		t.Fatalf("empty context ID = %q", got)
	}
}

func TestNilContextIsSafe(t *testing.T) {
	//lint:ignore SA1012 nil context handling is part of the contract.
	var nilCtx context.Context
	if got := ID(nilCtx); got != "" {
		t.Fatalf("ID(nil) = %q", got)
	}
	if got := ID(WithID(nilCtx, "acme")); got != "acme" {
		t.Fatalf("WithID(nil) = %q", got)
	}
}

func TestContextKeyIsPrivate(t *testing.T) {
	// A plain string key with the same text must not be read as a tenant.
	ctx := context.WithValue(context.Background(), "tenant", "spoofed") //nolint:staticcheck // deliberate collision attempt
	if got := ID(ctx); got != "" {
		t.Fatalf("string key leaked into tenant ID: %q", got)
	}
}

func TestScopeID(t *testing.T) {
	if got := ScopeID(context.Background(), "doc"); got != "doc" {
		t.Fatalf("single-tenant ScopeID = %q", got)
	}
	a := WithID(context.Background(), "a")
	if got := ScopeID(a, "doc"); got != "a\x00doc" {
		t.Fatalf("ScopeID = %q", got)
	}
	// The NUL separator keeps tenant/ID pairs unambiguous even when either
	// part contains ':' or other printable separators.
	ab := WithID(context.Background(), "a:b")
	if ScopeID(ab, "c") == ScopeID(a, "b:c") {
		t.Fatal("scoped IDs collide across tenants")
	}
	if ScopeID(a, "x") == ScopeID(WithID(context.Background(), "b"), "x") {
		t.Fatal("same ID in different tenants collides")
	}
}
