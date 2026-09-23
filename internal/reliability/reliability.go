// Package reliability defines storage and admission-control contracts for production deployments.
package reliability

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/provider"
)

// SQLStore and RedisStore are deliberately small adapters; applications provide their drivers.
type SQLStore interface {
	ExecContext(context.Context, string, ...any) error
	QueryContext(context.Context, string, ...any) (Rows, error)
}
type Rows interface {
	Close() error
	Next() bool
	Scan(...any) error
}
type RedisStore interface {
	Get(context.Context, string) (string, error)
	Set(context.Context, string, string, time.Duration) error
	Incr(context.Context, string) (int64, error)
}

type Quota struct {
	RequestsPerMinute int
	MaxTokens         int
	MaxCostUSD        float64
}
type Usage struct {
	Requests int
	Tokens   int
	CostUSD  float64
}

type Budget struct {
	mu     sync.Mutex
	limits map[string]Quota
	usage  map[string]Usage
	window time.Time
}

func NewBudget(limits map[string]Quota) *Budget {
	return &Budget{limits: limits, usage: make(map[string]Usage), window: time.Now().UTC()}
}
func (b *Budget) Allow(tenant string, tokens int, cost float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UTC()
	if now.Sub(b.window) >= time.Minute {
		b.usage = make(map[string]Usage)
		b.window = now
	}
	q, ok := b.limits[tenant]
	if !ok {
		return nil
	}
	u := b.usage[tenant]
	if q.RequestsPerMinute > 0 && u.Requests >= q.RequestsPerMinute {
		return fmt.Errorf("reliability: tenant %q request quota exceeded", tenant)
	}
	if q.MaxTokens > 0 && u.Tokens+tokens > q.MaxTokens {
		return fmt.Errorf("reliability: tenant %q token budget exceeded", tenant)
	}
	if q.MaxCostUSD > 0 && u.CostUSD+cost > q.MaxCostUSD {
		return fmt.Errorf("reliability: tenant %q cost budget exceeded", tenant)
	}
	b.usage[tenant] = Usage{Requests: u.Requests + 1, Tokens: u.Tokens + tokens, CostUSD: u.CostUSD + cost}
	return nil
}

type Concurrency struct{ sem chan struct{} }

func NewConcurrency(limit int) *Concurrency {
	if limit < 1 {
		limit = 1
	}
	return &Concurrency{sem: make(chan struct{}, limit)}
}
func (c *Concurrency) Acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *Concurrency) Release() {
	select {
	case <-c.sem:
	default:
	}
}

const backupFormat = "cortexgo-json-backup"

var (
	ErrInvalidBackup    = errors.New("reliability: invalid backup")
	ErrChecksumMismatch = errors.New("reliability: backup checksum mismatch")
	ErrEncryptionKey    = errors.New("reliability: invalid or missing encryption key")
)

type BackupOptions struct {
	// EncryptionKey enables AES-GCM encryption. AES accepts 16, 24, or 32 bytes.
	EncryptionKey []byte
}

type BackupMetadata struct {
	Format    string    `json:"format"`
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	SHA256    string    `json:"sha256"`
	Encrypted bool      `json:"encrypted"`
}

type backupEnvelope struct {
	BackupMetadata
	Nonce   string `json:"nonce,omitempty"`
	Payload string `json:"payload"`
}

// BackupJSON creates an atomic, checksummed backup without encryption.
func BackupJSON(src, dst string) error {
	return BackupJSONWithOptions(src, dst, BackupOptions{})
}

func BackupJSONWithOptions(src, dst string, options BackupOptions) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("reliability: backup read: %w", err)
	}
	if !json.Valid(data) {
		return fmt.Errorf("%w: source is not valid JSON", ErrInvalidBackup)
	}
	sum := sha256.Sum256(data)
	envelope := backupEnvelope{BackupMetadata: BackupMetadata{
		Format: backupFormat, Version: 1, CreatedAt: time.Now().UTC(),
		SHA256: fmt.Sprintf("%x", sum[:]), Encrypted: len(options.EncryptionKey) > 0,
	}}
	payload := data
	if envelope.Encrypted {
		payload, envelope.Nonce, err = encryptBackup(data, options.EncryptionKey)
		if err != nil {
			return err
		}
	}
	envelope.Payload = base64.StdEncoding.EncodeToString(payload)
	encoded, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return fmt.Errorf("reliability: encode backup: %w", err)
	}
	return atomicWriteFile(dst, encoded, 0o600)
}

func RestoreJSON(src, dst string) error {
	return RestoreJSONWithOptions(src, dst, BackupOptions{})
}

func RestoreJSONWithOptions(src, dst string, options BackupOptions) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("reliability: restore read: %w", err)
	}
	payload, err := decodeBackup(data, options)
	if err != nil {
		return err
	}
	return atomicWriteFile(dst, payload, 0o600)
}

func ReadBackupMetadata(path string) (BackupMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return BackupMetadata{}, err
	}
	var envelope backupEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.Format != backupFormat || envelope.Payload == "" {
		return BackupMetadata{}, fmt.Errorf("%w: unsupported backup envelope", ErrInvalidBackup)
	}
	return envelope.BackupMetadata, nil
}

func decodeBackup(data []byte, options BackupOptions) ([]byte, error) {
	var envelope backupEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidBackup, err)
	}
	// Restore legacy raw JSON backups created by earlier CortexGo versions.
	if envelope.Format == "" {
		if !json.Valid(data) {
			return nil, fmt.Errorf("%w: legacy backup is not valid JSON", ErrInvalidBackup)
		}
		return data, nil
	}
	if envelope.Format != backupFormat || envelope.Version != 1 || envelope.Payload == "" {
		return nil, fmt.Errorf("%w: unsupported format or version", ErrInvalidBackup)
	}
	payload, err := base64.StdEncoding.DecodeString(envelope.Payload)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid payload encoding", ErrInvalidBackup)
	}
	if envelope.Encrypted {
		payload, err = decryptBackup(payload, envelope.Nonce, options.EncryptionKey)
		if err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(payload)
	if fmt.Sprintf("%x", sum[:]) != envelope.SHA256 {
		return nil, ErrChecksumMismatch
	}
	if !json.Valid(payload) {
		return nil, fmt.Errorf("%w: restored payload is not valid JSON", ErrInvalidBackup)
	}
	return payload, nil
}

func encryptBackup(plaintext, key []byte) ([]byte, string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, "", fmt.Errorf("reliability: generate backup nonce: %w", err)
	}
	return gcm.Seal(nil, nonce, plaintext, nil), base64.StdEncoding.EncodeToString(nonce), nil
}

func decryptBackup(ciphertext []byte, encodedNonce string, key []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.StdEncoding.DecodeString(encodedNonce)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("%w: invalid nonce", ErrInvalidBackup)
	}
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt backup", ErrEncryptionKey)
	}
	return plaintext, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 16 && len(key) != 24 && len(key) != 32 {
		return nil, fmt.Errorf("%w: AES key must be 16, 24, or 32 bytes", ErrEncryptionKey)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEncryptionKey, err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("reliability: create AES-GCM: %w", err)
	}
	return gcm, nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("reliability: create destination directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".cortexgo-backup-*")
	if err != nil {
		return fmt.Errorf("reliability: create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reliability: secure temporary file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reliability: write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reliability: sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("reliability: close temporary file: %w", err)
	}
	written, err := os.ReadFile(tmpName)
	if err != nil {
		return fmt.Errorf("reliability: verify temporary file: %w", err)
	}
	want, got := sha256.Sum256(data), sha256.Sum256(written)
	if want != got {
		return fmt.Errorf("reliability: temporary file verification failed")
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("reliability: commit file: %w", err)
	}
	if directory, err := os.Open(dir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func Cost(usage provider.Usage, promptPer1K, completionPer1K float64) float64 {
	return float64(usage.PromptTokens)/1000*promptPer1K + float64(usage.CompletionTokens)/1000*completionPer1K
}
