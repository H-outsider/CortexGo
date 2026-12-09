package security

import (
	"encoding/json"
	"errors"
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

func TestAPIKeyStoreRejectsEmptyAndUnknownKeys(t *testing.T) {
	store := NewAPIKeyStore()
	store.Put("", Identity{Tenant: "t"})
	if _, ok := store.Authenticate(""); ok {
		t.Fatal("empty API key authenticated")
	}
	if _, ok := store.Authenticate("cgk_unknown"); ok {
		t.Fatal("unknown API key authenticated")
	}
	var zero APIKeyStore
	if _, ok := zero.Authenticate("x"); ok {
		t.Fatal("zero-value store authenticated")
	}
	zero.Put("x", Identity{Tenant: "t"})
	if _, ok := zero.Authenticate("x"); !ok {
		t.Fatal("zero-value store did not accept Put")
	}
}

func TestAPIKeyStoreRevocationPaths(t *testing.T) {
	store := NewAPIKeyStore()
	store.Put("plain-key", Identity{Subject: "s", Tenant: "t", Roles: []string{"chat"}})
	store.Revoke("plain-key")
	if _, ok := store.Authenticate("plain-key"); ok {
		t.Fatal("revoked key authenticated")
	}
	store.Revoke("plain-key") // idempotent
	if err := store.RevokeID("missing"); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("RevokeID missing err = %v", err)
	}
	if _, err := store.Rotate("missing", time.Hour); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("Rotate missing err = %v", err)
	}
	if err := store.revokeHash("nope"); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("revokeHash err = %v", err)
	}
	// A revoked key cannot be rotated back into existence.
	meta := store.List()
	if len(meta) != 1 {
		t.Fatalf("list = %#v", meta)
	}
	if _, err := store.Rotate(meta[0].ID, time.Hour); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("rotate revoked err = %v", err)
	}
}

func TestAPIKeyIdentityExpiryAndIsolation(t *testing.T) {
	store := NewAPIKeyStore()
	store.Put("expired", Identity{Tenant: "t", ExpiresAt: time.Now().Add(-time.Second)})
	if _, ok := store.Authenticate("expired"); ok {
		t.Fatal("key with expired identity authenticated")
	}
	roles := []string{"chat"}
	store.Put("k", Identity{Tenant: "t", Roles: roles})
	roles[0] = "admin"
	id, ok := store.Authenticate("k")
	if !ok || id.Roles[0] != "chat" {
		t.Fatalf("stored roles aliased caller slice: %#v", id)
	}
	id.Roles[0] = "admin"
	if again, _ := store.Authenticate("k"); again.Roles[0] != "chat" {
		t.Fatal("returned roles aliased stored slice")
	}
}

func TestAPIKeyStoreLoadRejectsInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	store := NewAPIKeyStore()
	if err := store.Load(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing file loaded")
	}
	for name, content := range map[string]string{
		"garbage.json":     "not json",
		"short-hash.json":  `{"version":1,"keys":[{"hash":"abc","id":"i","prefix":"p"}]}`,
		"missing-id.json":  `{"version":1,"keys":[{"hash":"` + strings.Repeat("a", 64) + `","prefix":"p"}]}`,
		"legacy-bad.json":  `{"abc":{"Tenant":"t"}}`,
		"wrong-shape.json": `[1,2,3]`,
	} {
		if err := store.Load(write(name, content)); err == nil {
			t.Errorf("%s loaded", name)
		}
	}
}

func TestAPIKeySaveUsesPrivatePermissions(t *testing.T) {
	store := NewAPIKeyStore()
	if _, err := store.Create(Identity{Tenant: "t"}, 0); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := store.Save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
}
