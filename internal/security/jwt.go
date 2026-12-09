package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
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
	// macs pools keyed HMAC states; hmac.New allocates several buffers and
	// precomputes the padded key, which dominated per-request verify cost.
	macs *sync.Pool
}

func newJWTKey(secret []byte) jwtKey {
	owned := append([]byte(nil), secret...)
	return jwtKey{Secret: owned, macs: &sync.Pool{New: func() any { return hmac.New(sha256.New, owned) }}}
}

// sum appends HMAC-SHA256(input) to dst.
func (k jwtKey) sum(dst []byte, input string) []byte {
	mac := k.macs.Get().(hash.Hash)
	mac.Reset()
	_, _ = io.WriteString(mac, input)
	dst = mac.Sum(dst)
	k.macs.Put(mac)
	return dst
}

type JWTVerifier struct {
	mu     sync.RWMutex
	keys   map[string]jwtKey
	config JWTConfig
}

func NewJWTVerifier(secret []byte) *JWTVerifier {
	return NewJWTVerifierWithConfig(secret, JWTConfig{})
}

// MinHMACKeyBytes is the minimum HS256 key length (RFC 7518 section 3.2
// requires a key at least as long as the hash output). Shorter keys are
// accepted by the constructor for compatibility but never verify a token.
const MinHMACKeyBytes = sha256.Size

func NewJWTVerifierWithConfig(secret []byte, config JWTConfig) *JWTVerifier {
	config.Audiences = append([]string(nil), config.Audiences...)
	if config.ClockSkew < 0 {
		config.ClockSkew = 0
	}
	v := &JWTVerifier{keys: make(map[string]jwtKey), config: config}
	v.keys["default"] = newJWTKey(secret)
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
	v.keys[kid] = newJWTKey(secret)
}

func (v *JWTVerifier) RevokeKey(kid string) {
	v.mu.Lock()
	delete(v.keys, kid)
	v.mu.Unlock()
}

var strictBase64 = base64.RawURLEncoding.Strict()

func (v *JWTVerifier) Verify(token string) (Identity, error) {
	headerPart, rest, ok := strings.Cut(token, ".")
	if !ok {
		return Identity{}, ErrJWTInvalid
	}
	payloadPart, signaturePart, ok := strings.Cut(rest, ".")
	if !ok || strings.IndexByte(signaturePart, '.') >= 0 {
		return Identity{}, ErrJWTInvalid
	}
	signingInput := token[:len(headerPart)+1+len(payloadPart)]
	dec := base64.RawURLEncoding
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	headerBytes, err := dec.DecodeString(headerPart)
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Alg != "HS256" || header.Kid == "" {
		return Identity{}, ErrJWTInvalid
	}

	v.mu.RLock()
	key, ok := v.keys[header.Kid]
	config := v.config
	now := v.nowLocked()
	v.mu.RUnlock()
	if !ok || len(key.Secret) < MinHMACKeyBytes || (!key.RetireAt.IsZero() && !now.Before(key.RetireAt)) {
		return Identity{}, ErrJWTSigningKey
	}
	var signature, expected [sha256.Size]byte
	if dec.DecodedLen(len(signaturePart)) != sha256.Size {
		return Identity{}, ErrJWTInvalid
	}
	// Strict decoding rejects non-zero trailing bits, so each signature has
	// exactly one valid encoding and tokens are not malleable.
	if n, err := strictBase64.Decode(signature[:], []byte(signaturePart)); err != nil || n != sha256.Size {
		return Identity{}, ErrJWTInvalid
	}
	if !hmac.Equal(key.sum(expected[:0], signingInput), signature[:]) {
		return Identity{}, ErrJWTInvalid
	}

	var claims jwtClaims
	claimsBytes, err := dec.DecodeString(payloadPart)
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
	if len(data) > 0 && data[0] == '"' {
		var single string
		if err := json.Unmarshal(data, &single); err != nil {
			return fmt.Errorf("invalid JWT audience: %w", err)
		}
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
