package security

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPIKeyLifecycleAndUsage(t *testing.T) {
	store := NewAPIKeyStore()
	created, err := store.Create(Identity{Subject: "user-1", Tenant: "tenant-a", Roles: []string{"chat"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if created.Key == "" || !strings.HasPrefix(created.Key, "cgk_") || created.Prefix == created.Key {
		t.Fatalf("created key metadata = %#v", created)
	}
	identity, ok := store.Authenticate(created.Key)
	if !ok || identity.Subject != "user-1" || identity.Tenant != "tenant-a" {
		t.Fatalf("identity=%#v ok=%v", identity, ok)
	}
	metadata := store.List()
	if len(metadata) != 1 || metadata[0].LastUsedAt.IsZero() || metadata[0].CreatedAt.IsZero() {
		t.Fatalf("metadata = %#v", metadata)
	}
	if err := store.RevokeID(created.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Authenticate(created.Key); ok {
		t.Fatal("revoked key authenticated")
	}
}

func TestAPIKeyExpirationAndRotation(t *testing.T) {
	store := NewAPIKeyStore()
	expiring, err := store.Create(Identity{Tenant: "tenant-a"}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, ok := store.Authenticate(expiring.Key); ok {
		t.Fatal("expired key authenticated")
	}

	old, err := store.Create(Identity{Subject: "user", Tenant: "tenant-a"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := store.Rotate(old.ID, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID == old.ID || replacement.Key == old.Key {
		t.Fatal("rotation did not create a new key")
	}
	if _, ok := store.Authenticate(old.Key); ok {
		t.Fatal("old key remained active after rotation")
	}
	if identity, ok := store.Authenticate(replacement.Key); !ok || identity.Subject != "user" {
		t.Fatalf("replacement identity=%#v ok=%v", identity, ok)
	}
}

func TestAPIKeyPersistenceStoresOnlyHash(t *testing.T) {
	store := NewAPIKeyStore()
	created, err := store.Create(Identity{Subject: "user", Tenant: "tenant-a"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Authenticate(created.Key); !ok {
		t.Fatal("created key did not authenticate")
	}
	path := filepath.Join(t.TempDir(), "nested", "api-keys.json")
	if err := store.Save(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), created.Key) {
		t.Fatal("plaintext API key was persisted")
	}
	if !strings.Contains(string(data), keyHash(created.Key)) {
		t.Fatal("API key hash was not persisted")
	}

	reopened := NewAPIKeyStore()
	if err := reopened.Load(path); err != nil {
		t.Fatal(err)
	}
	if identity, ok := reopened.Authenticate(created.Key); !ok || identity.Tenant != "tenant-a" {
		t.Fatalf("persisted key identity=%#v ok=%v", identity, ok)
	}
	metadata := reopened.List()
	if len(metadata) != 1 || metadata[0].LastUsedAt.IsZero() {
		t.Fatalf("persisted metadata = %#v", metadata)
	}
}

func TestAPIKeyStoreLoadsLegacyHashFormat(t *testing.T) {
	secret := "legacy-secret"
	legacy := map[string]Identity{keyHash(secret): {Subject: "legacy", Tenant: "tenant"}}
	data, _ := json.Marshal(legacy)
	path := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewAPIKeyStore()
	if err := store.Load(path); err != nil {
		t.Fatal(err)
	}
	if identity, ok := store.Authenticate(secret); !ok || identity.Subject != "legacy" {
		t.Fatalf("legacy identity=%#v ok=%v", identity, ok)
	}
}
