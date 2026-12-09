package security

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cortexgo/cortexgo/internal/knowledge"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

func TestPermissionStoreAdminGrantDoesNotApplyToEveryone(t *testing.T) {
	store := NewPermissionStore()
	store.Grant("admin", "keys", "delete")
	store.Grant("reader", "docs", "read")

	if store.Allow(Identity{Roles: []string{"reader"}}, "keys", "delete") {
		t.Fatal("permission granted to the admin role was allowed for a non-admin identity")
	}
	if store.Allow(Identity{}, "keys", "delete") {
		t.Fatal("permission granted to the admin role was allowed for an identity without roles")
	}
	if !store.Allow(Identity{Roles: []string{"admin"}}, "keys", "delete") {
		t.Fatal("admin identity was denied an admin permission")
	}
	if !store.Allow(Identity{Roles: []string{"guest", "reader"}}, "docs", "read") {
		t.Fatal("reader identity was denied a reader permission")
	}
	if store.Allow(Identity{Roles: []string{"reader"}}, "docs", "write") {
		t.Fatal("ungranted action was allowed")
	}
}

func TestRedactAndAudit(t *testing.T) {
	got := Redact("api_key=abc123, password: hunter2 token=xyz")
	for _, secret := range []string{"abc123", "hunter2", "xyz"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Redact leaked %q: %s", secret, got)
		}
	}
	var event AuditEvent
	Audit(func(e AuditEvent) { event = e }, Identity{Subject: "u", Tenant: "t"}, "delete", "keys", "denied", "secret=s3cr3t")
	if event.Subject != "u" || event.Tenant != "t" || strings.Contains(event.Detail, "s3cr3t") || event.Time.IsZero() {
		t.Fatalf("audit event = %#v", event)
	}
	Audit(nil, Identity{}, "", "", "", "") // nil logger must not panic
}

func TestSanitizePromptKeepsValidUTF8WhenTruncating(t *testing.T) {
	input := strings.Repeat("a", 99999) + "中文" + "\x00"
	got := SanitizePrompt(input)
	if !utf8.ValidString(got) {
		t.Fatal("truncation split a multi-byte rune")
	}
	if len(got) > 100000 || strings.Contains(got, "\x00") {
		t.Fatalf("len=%d", len(got))
	}
	if SanitizePrompt("a\x00b") != "ab" {
		t.Fatal("NUL bytes were not removed")
	}
}

func TestParseBearerAndRequestAuthenticators(t *testing.T) {
	for _, header := range []string{"", "Basic abc", "bearer abc", "Bearer ", "Bearer    "} {
		if _, err := ParseBearer(header); err == nil {
			t.Fatalf("ParseBearer(%q) succeeded", header)
		}
	}
	if token, err := ParseBearer("Bearer abc "); err != nil || token != "abc" {
		t.Fatalf("token=%q err=%v", token, err)
	}

	store := NewAPIKeyStore()
	store.Put("key-1", Identity{Subject: "s", Tenant: "t"})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, ok := APIKeyRequestAuthenticator(store)(req); ok {
		t.Fatal("request without API key authenticated")
	}
	req.Header.Set("X-API-Key", "key-1")
	if id, ok := APIKeyRequestAuthenticator(store)(req); !ok || id.Tenant != "t" {
		t.Fatalf("id=%#v ok=%v", id, ok)
	}
	if _, ok := APIKeyAuthenticator(nil)("key-1"); ok {
		t.Fatal("nil store authenticated")
	}

	now := time.Now()
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifier(secret)
	req.Header.Set("Authorization", "Bearer "+signJWT(t, "default", secret, map[string]any{"tenant_id": "t", "exp": now.Add(time.Hour).Unix()}))
	if id, ok := JWTRequestAuthenticator(verifier)(req); !ok || id.Tenant != "t" {
		t.Fatalf("id=%#v ok=%v", id, ok)
	}
	if _, ok := BearerAuthenticator(nil)(req.Header.Get("Authorization")); ok {
		t.Fatal("nil verifier authenticated")
	}
	if _, err := verifier.AuthenticateBearer("Token abc"); err == nil {
		t.Fatal("non-bearer header authenticated")
	}
}

func TestBlockedIPCoversSpecialPurposeRanges(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"0.0.0.0", "0.1.2.3", "100.100.100.200", "100.64.0.1", "192.0.0.170",
		"198.18.0.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fc00::1", "fd00:ec2::254", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe",
		"2002:7f00:1::", "2002:a9fe:a9fe::",
	}
	for _, raw := range blocked {
		if !IsBlockedIP(net.ParseIP(raw)) {
			t.Errorf("%s should be blocked", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111", "2002:808:808::"} {
		if IsBlockedIP(net.ParseIP(raw)) {
			t.Errorf("%s should be allowed", raw)
		}
	}
	if !IsBlockedIP(nil) {
		t.Error("nil IP should be blocked")
	}
}

func TestValidateRemoteURLRejectsSpecialAddresses(t *testing.T) {
	for _, raw := range []string{
		"http://example.com", "ftp://example.com", "https://", "://bad",
		"https://127.0.0.1/", "https://0.0.0.0/", "https://[::]/", "https://[::ffff:127.0.0.1]/",
		"https://100.100.100.200/latest/meta-data", "https://169.254.169.254/", "https://localhost/",
	} {
		if err := ValidateRemoteURL(raw); err == nil {
			t.Errorf("ValidateRemoteURL(%q) succeeded", raw)
		}
	}
	if err := ValidateRemoteURL("https://8.8.8.8/"); err != nil {
		t.Fatalf("public IP rejected: %v", err)
	}
}

func TestSafeHTTPClientBlocksPrivateAddressesAtDialTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()

	// The hostname resolves to loopback only during dialing, which is the
	// DNS-rebinding case that parse-time validation cannot catch.
	url := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	client := NewSafeHTTPClient(SafeHTTPClientConfig{AllowHTTP: true, Timeout: 5 * time.Second})
	resp, err := client.Get(url)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("dial to loopback succeeded")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("err = %v, want ErrBlockedAddress", err)
	}

	strict := NewSafeHTTPClient(SafeHTTPClientConfig{})
	if _, err := strict.Get("http://8.8.8.8/"); err == nil || !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("plain HTTP should be rejected before dialing: %v", err)
	}
}

func TestSafeHTTPClientRevalidatesRedirects(t *testing.T) {
	client := NewSafeHTTPClient(SafeHTTPClientConfig{})
	via := []*http.Request{httptest.NewRequest(http.MethodGet, "https://example.com/", nil)}
	next := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	if err := client.CheckRedirect(next, via); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("https->http redirect err = %v", err)
	}
	next = httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	many := make([]*http.Request, 10)
	if err := client.CheckRedirect(next, many); err == nil {
		t.Fatal("redirect loop was not bounded")
	}
	if err := client.CheckRedirect(next, via); err != nil {
		t.Fatalf("https redirect rejected: %v", err)
	}
}

func TestValidateUpload(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	allowed := map[string]bool{".txt": true}
	for _, path := range []string{"", "../x.txt", "a/b.txt", "x.exe"} {
		if err := ValidateUpload(path, 0, allowed); err == nil {
			t.Errorf("ValidateUpload(%q) succeeded", path)
		}
	}
	if err := ValidateUpload("x.TXT", 0, allowed); err != nil {
		t.Fatal(err)
	}
	if err := ValidateUpload("missing.txt", 10, allowed); err == nil {
		t.Fatal("missing file passed size check")
	}
}

func TestSecurityWithTenantSetsSharedTenantContext(t *testing.T) {
	ctx := WithTenant(context.Background(), "acme")
	if tenant.ID(ctx) != "acme" {
		t.Fatalf("tenant.ID = %q", tenant.ID(ctx))
	}
	if id, ok := TenantFromContext(tenant.WithID(context.Background(), "other")); !ok || id != "other" {
		t.Fatalf("TenantFromContext fallback = %q %v", id, ok)
	}
	if _, ok := TenantFromContext(context.Background()); ok {
		t.Fatal("empty context reported a tenant")
	}
}

func TestTenantVectorCannotRemoveOtherTenantsDocuments(t *testing.T) {
	db := knowledge.NewInMemoryVectorIndex()
	store := TenantVector{DB: db}
	a := WithTenant(context.Background(), "a")
	b := WithTenant(context.Background(), "b")
	meta := map[string]string{"source": "shared"}
	chunks := []knowledge.Chunk{{ID: "c1", DocumentID: "doc", Text: "secret", Metadata: meta}}
	if err := store.Upsert(a, chunks, [][]float64{{1, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveDocument(b, "doc"); err != nil {
		t.Fatal(err)
	}
	results, err := store.SearchVector(a, []float64{1, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("tenant b removed tenant a's document; results=%v", results)
	}
	if got, err := store.SearchVector(b, []float64{1, 0}, 5); err != nil || len(got) != 0 {
		t.Fatalf("tenant b saw tenant a's data: %v %v", got, err)
	}
	if got, err := store.SearchVectorWithFilter(b, []float64{1, 0}, 5, knowledge.MetadataFilter{"tenant_id": "a"}); err != nil || len(got) != 0 {
		t.Fatalf("filter override leaked tenant a data: %v %v", got, err)
	}
	if _, ok := meta["tenant_id"]; ok {
		t.Error("Upsert mutated the caller's metadata map")
	}
	if err := store.RemoveDocument(context.Background(), "doc"); err == nil {
		t.Fatal("RemoveDocument without tenant succeeded")
	}
	if err := store.Upsert(context.Background(), nil, nil); err == nil {
		t.Fatal("Upsert without tenant succeeded")
	}
	if _, err := store.SearchVector(WithTenant(context.Background(), "  "), []float64{1}, 1); err == nil {
		t.Fatal("blank tenant accepted")
	}
}
