package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrJWTInvalid          = errors.New("security: invalid JWT")
	ErrJWTExpired          = errors.New("security: JWT expired")
	ErrJWTNotYetValid      = errors.New("security: JWT not yet valid")
	ErrJWTIssuerMismatch   = errors.New("security: JWT issuer mismatch")
	ErrJWTAudienceMismatch = errors.New("security: JWT audience mismatch")
	ErrJWTSigningKey       = errors.New("security: JWT signing key unavailable")
)

type JWTConfig struct {
	Issuer         string
	Audiences      []string
	ClockSkew      time.Duration
	RotationWindow time.Duration
	Now            func() time.Time
}

type jwtKey struct {
	Secret   []byte
	RetireAt time.Time
}

type JWTVerifier struct {
	mu     sync.RWMutex
	keys   map[string]jwtKey
	config JWTConfig
}

func NewJWTVerifier(secret []byte) *JWTVerifier {
	return NewJWTVerifierWithConfig(secret, JWTConfig{})
}

func NewJWTVerifierWithConfig(secret []byte, config JWTConfig) *JWTVerifier {
	config.Audiences = append([]string(nil), config.Audiences...)
	v := &JWTVerifier{keys: make(map[string]jwtKey), config: config}
	v.keys["default"] = jwtKey{Secret: append([]byte(nil), secret...)}
	return v
}

// Rotate installs a new signing key. When RotationWindow is configured,
// existing keys remain valid only until the end of that overlap window.
func (v *JWTVerifier) Rotate(kid string, secret []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.nowLocked()
	if v.config.RotationWindow > 0 {
		retireAt := now.Add(v.config.RotationWindow)
		for id, key := range v.keys {
			if id != kid && key.RetireAt.IsZero() {
				key.RetireAt = retireAt
				v.keys[id] = key
			}
		}
	}
	v.keys[kid] = jwtKey{Secret: append([]byte(nil), secret...)}
}

func (v *JWTVerifier) RevokeKey(kid string) {
	v.mu.Lock()
	delete(v.keys, kid)
	v.mu.Unlock()
}

func (v *JWTVerifier) Verify(token string) (Identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Identity{}, ErrJWTInvalid
	}
	dec := base64.RawURLEncoding
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	headerBytes, err := dec.DecodeString(parts[0])
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Alg != "HS256" || header.Kid == "" {
		return Identity{}, ErrJWTInvalid
	}

	v.mu.RLock()
	key, ok := v.keys[header.Kid]
	config := v.config
	now := v.nowLocked()
	v.mu.RUnlock()
	if !ok || len(key.Secret) == 0 || (!key.RetireAt.IsZero() && !now.Before(key.RetireAt)) {
		return Identity{}, ErrJWTSigningKey
	}
	mac := hmac.New(sha256.New, key.Secret)
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	signature, err := dec.DecodeString(parts[2])
	if err != nil || subtle.ConstantTimeCompare(mac.Sum(nil), signature) != 1 {
		return Identity{}, ErrJWTInvalid
	}

	var claims jwtClaims
	claimsBytes, err := dec.DecodeString(parts[1])
	if err != nil || json.Unmarshal(claimsBytes, &claims) != nil {
		return Identity{}, ErrJWTInvalid
	}
	if claims.Exp <= 0 || !now.Before(time.Unix(claims.Exp, 0).Add(config.ClockSkew)) {
		return Identity{}, ErrJWTExpired
	}
	if claims.Nbf > 0 && time.Unix(claims.Nbf, 0).After(now.Add(config.ClockSkew)) {
		return Identity{}, ErrJWTNotYetValid
	}
	if claims.Iat > 0 && time.Unix(claims.Iat, 0).After(now.Add(config.ClockSkew)) {
		return Identity{}, ErrJWTNotYetValid
	}
	if config.Issuer != "" && claims.Iss != config.Issuer {
		return Identity{}, ErrJWTIssuerMismatch
	}
	if len(config.Audiences) > 0 && !audienceMatches(claims.Aud, config.Audiences) {
		return Identity{}, ErrJWTAudienceMismatch
	}
	return Identity{
		Subject: claims.Sub, Tenant: claims.Tenant, Roles: append([]string(nil), claims.Roles...),
		ExpiresAt: time.Unix(claims.Exp, 0),
	}, nil
}

func (v *JWTVerifier) nowLocked() time.Time {
	if v.config.Now != nil {
		return v.config.Now().UTC()
	}
	return time.Now().UTC()
}

type jwtClaims struct {
	Sub    string        `json:"sub"`
	Tenant string        `json:"tenant_id"`
	Roles  []string      `json:"roles"`
	Iss    string        `json:"iss"`
	Aud    audienceClaim `json:"aud"`
	Exp    int64         `json:"exp"`
	Nbf    int64         `json:"nbf"`
	Iat    int64         `json:"iat"`
}

type audienceClaim []string

func (a *audienceClaim) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*a = []string{single}
		return nil
	}
	var multiple []string
	if err := json.Unmarshal(data, &multiple); err != nil {
		return fmt.Errorf("invalid JWT audience: %w", err)
	}
	*a = multiple
	return nil
}

func audienceMatches(tokenAudiences, allowed []string) bool {
	for _, tokenAudience := range tokenAudiences {
		for _, expected := range allowed {
			if tokenAudience == expected {
				return true
			}
		}
	}
	return false
}
