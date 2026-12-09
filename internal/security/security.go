package security

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Identity struct {
	Subject, Tenant string
	Roles           []string
	ExpiresAt       time.Time
}

type PermissionStore struct {
	mu    sync.RWMutex
	Roles map[string]map[string]struct{} `json:"roles"`
}

func NewPermissionStore() *PermissionStore {
	return &PermissionStore{Roles: map[string]map[string]struct{}{}}
}
func (p *PermissionStore) Grant(role, resource, action string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Roles[role] == nil {
		p.Roles[role] = map[string]struct{}{}
	}
	p.Roles[role][resource+":"+action] = struct{}{}
}

// Allow reports whether any of the identity's own roles grants the permission.
// Permissions granted to a role apply only to identities holding that role.
func (p *PermissionStore) Allow(id Identity, resource, action string) bool {
	permission := resource + ":" + action
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, r := range id.Roles {
		if _, ok := p.Roles[r][permission]; ok {
			return true
		}
	}
	return false
}

var secretPattern = regexp.MustCompile(`(?i)(api[_-]?key|authorization|password|secret|token)(\s*[:=]\s*)[^,\s]+`)

func Redact(s string) string { return secretPattern.ReplaceAllString(s, "$1$2[REDACTED]") }

// MaxPromptBytes is the maximum prompt length kept by SanitizePrompt.
const MaxPromptBytes = 100000

// SanitizePrompt removes NUL bytes and truncates to MaxPromptBytes without
// splitting a multi-byte UTF-8 sequence.
func SanitizePrompt(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	if len(s) > MaxPromptBytes {
		cut := MaxPromptBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

type AuditEvent struct {
	Time     time.Time `json:"time"`
	Subject  string    `json:"subject,omitempty"`
	Tenant   string    `json:"tenant,omitempty"`
	Action   string    `json:"action,omitempty"`
	Resource string    `json:"resource,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}
type AuditLogger func(AuditEvent)

func Audit(logger AuditLogger, id Identity, action, resource, outcome, detail string) {
	if logger != nil {
		logger(AuditEvent{Time: time.Now().UTC(), Subject: id.Subject, Tenant: id.Tenant, Action: action, Resource: resource, Outcome: outcome, Detail: Redact(detail)})
	}
}

func ParseBearer(v string) (string, error) {
	const p = "Bearer "
	if !strings.HasPrefix(v, p) {
		return "", fmt.Errorf("missing bearer token")
	}
	t := strings.TrimSpace(strings.TrimPrefix(v, p))
	if t == "" {
		return "", errors.New("empty bearer token")
	}
	return t, nil
}

func (v *JWTVerifier) AuthenticateBearer(header string) (Identity, error) {
	token, err := ParseBearer(header)
	if err != nil {
		return Identity{}, err
	}
	return v.Verify(token)
}

func APIKeyAuthenticator(store *APIKeyStore) func(string) (Identity, bool) {
	return func(key string) (Identity, bool) {
		if store == nil {
			return Identity{}, false
		}
		return store.Authenticate(key)
	}
}
func BearerAuthenticator(verifier *JWTVerifier) func(string) (Identity, bool) {
	return func(header string) (Identity, bool) {
		if verifier == nil {
			return Identity{}, false
		}
		id, e := verifier.AuthenticateBearer(header)
		return id, e == nil
	}
}

func APIKeyRequestAuthenticator(store *APIKeyStore) func(*http.Request) (Identity, bool) {
	return func(r *http.Request) (Identity, bool) { return APIKeyAuthenticator(store)(r.Header.Get("X-API-Key")) }
}

func JWTRequestAuthenticator(verifier *JWTVerifier) func(*http.Request) (Identity, bool) {
	return func(r *http.Request) (Identity, bool) {
		return BearerAuthenticator(verifier)(r.Header.Get("Authorization"))
	}
}
