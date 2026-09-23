package reliability

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBudgetAndConcurrency(t *testing.T) {
	b := NewBudget(map[string]Quota{"t": {RequestsPerMinute: 1, MaxTokens: 10, MaxCostUSD: 1}})
	if err := b.Allow("t", 5, .5); err != nil {
		t.Fatal(err)
	}
	if err := b.Allow("t", 1, .1); err == nil {
		t.Fatal("expected quota error")
	}
	c := NewConcurrency(1)
	if err := c.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		done <- c.Acquire(ctx)
	}()
	if err := <-done; err == nil {
		t.Fatal("expected backpressure")
	}
	c.Release()
}

func TestAdmissionControllerRejectsEachLimitWithRecognizableReason(t *testing.T) {
	tests := []struct {
		name   string
		limit  AdmissionLimit
		first  AdmissionRequest
		second AdmissionRequest
		reason AdmissionReason
	}{
		{
			name: "requests", limit: AdmissionLimit{Requests: 1},
			first: AdmissionRequest{Tenant: "acme"}, second: AdmissionRequest{Tenant: "acme"},
			reason: AdmissionRequests,
		},
		{
			name: "concurrency", limit: AdmissionLimit{MaxConcurrent: 1},
			first: AdmissionRequest{Tenant: "acme"}, second: AdmissionRequest{Tenant: "acme"},
			reason: AdmissionConcurrency,
		},
		{
			name: "tokens", limit: AdmissionLimit{MaxTokens: 10},
			first: AdmissionRequest{Tenant: "acme", EstimatedTokens: 6}, second: AdmissionRequest{Tenant: "acme", EstimatedTokens: 5},
			reason: AdmissionTokens,
		},
		{
			name: "cost", limit: AdmissionLimit{MaxCostUSD: 1},
			first: AdmissionRequest{Tenant: "acme", EstimatedCostUSD: .6}, second: AdmissionRequest{Tenant: "acme", EstimatedCostUSD: .5},
			reason: AdmissionCost,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			controller := NewAdmissionController(map[string]AdmissionLimit{"acme": test.limit})
			permit, err := controller.Acquire(context.Background(), test.first)
			if err != nil {
				t.Fatal(err)
			}
			// Keep the first permit open only for the concurrency case. Other
			// limits persist usage after a request completes.
			if test.reason != AdmissionConcurrency {
				if err := permit.Settle(test.first.EstimatedTokens, test.first.EstimatedCostUSD); err != nil {
					t.Fatal(err)
				}
			}
			_, err = controller.Acquire(context.Background(), test.second)
			var rejection *AdmissionError
			if !errors.Is(err, ErrAdmissionRejected) || !errors.As(err, &rejection) || rejection.Reason != test.reason {
				t.Fatalf("rejection = %#v, err=%v", rejection, err)
			}
			code, _, status := rejection.PublicError()
			if code == "" || status != 429 {
				t.Fatalf("public error = %q, %d", code, status)
			}
			_ = permit.Settle(test.first.EstimatedTokens, test.first.EstimatedCostUSD)
		})
	}
}

func TestAdmissionControllerSettlesActualUsageAndIsolatesTenants(t *testing.T) {
	controller := NewAdmissionController(nil, AdmissionLimit{MaxConcurrent: 1, MaxTokens: 10, MaxCostUSD: 1})
	permit, err := controller.Acquire(context.Background(), AdmissionRequest{
		Tenant: "one", EstimatedTokens: 4, EstimatedCostUSD: .25,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controller.Acquire(context.Background(), AdmissionRequest{Tenant: "two", EstimatedTokens: 10}); err != nil {
		t.Fatalf("different tenant should be isolated: %v", err)
	}
	if err := permit.Settle(7, .75); err != nil {
		t.Fatal(err)
	}
	usage := controller.Snapshot("one")
	if usage.Requests != 1 || usage.InFlight != 0 || usage.Tokens != 7 || usage.CostUSD != .75 {
		t.Fatalf("usage after settlement = %#v", usage)
	}
	if _, err := controller.Acquire(context.Background(), AdmissionRequest{Tenant: "one", EstimatedTokens: 4}); err == nil {
		t.Fatal("expected settled token usage to reject the next request")
	}
}

func TestAdmissionControllerSettlementDetectsUnderestimatedBudget(t *testing.T) {
	controller := NewAdmissionController(map[string]AdmissionLimit{"acme": {MaxTokens: 5}})
	permit, err := controller.Acquire(context.Background(), AdmissionRequest{Tenant: "acme", EstimatedTokens: 2})
	if err != nil {
		t.Fatal(err)
	}
	err = permit.Settle(6, 0)
	var rejection *AdmissionError
	if !errors.As(err, &rejection) || rejection.Reason != AdmissionTokens {
		t.Fatalf("settlement error = %v", err)
	}
	if usage := controller.Snapshot("acme"); usage.InFlight != 0 || usage.Tokens != 6 {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestBackupAndRestoreJSONAtomically(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.json")
	backup := filepath.Join(dir, "backups", "source.backup.json")
	restored := filepath.Join(dir, "restore", "source.json")
	original := []byte(`{"name":"cortexgo","version":1}`)
	if err := os.WriteFile(src, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := BackupJSON(src, backup); err != nil {
		t.Fatal(err)
	}
	metadata, err := ReadBackupMetadata(backup)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Format != backupFormat || metadata.Version != 1 || metadata.SHA256 == "" || metadata.Encrypted {
		t.Fatalf("metadata = %#v", metadata)
	}
	if err := RestoreJSON(backup, restored); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(restored)
	if err != nil || string(got) != string(original) {
		t.Fatalf("restored=%s err=%v", got, err)
	}
}

func TestEncryptedBackupRequiresCorrectKey(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.json")
	backup := filepath.Join(dir, "encrypted.backup.json")
	dst := filepath.Join(dir, "restored.json")
	key := []byte("0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(src, []byte(`{"secret":"value"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := BackupJSONWithOptions(src, backup, BackupOptions{EncryptionKey: key}); err != nil {
		t.Fatal(err)
	}
	metadata, err := ReadBackupMetadata(backup)
	if err != nil || !metadata.Encrypted {
		t.Fatalf("metadata=%#v err=%v", metadata, err)
	}
	if err := RestoreJSON(backup, dst); !errors.Is(err, ErrEncryptionKey) {
		t.Fatalf("missing key error = %v", err)
	}
	if err := RestoreJSONWithOptions(backup, dst, BackupOptions{EncryptionKey: []byte("abcdef0123456789abcdef0123456789")}); !errors.Is(err, ErrEncryptionKey) {
		t.Fatalf("wrong key error = %v", err)
	}
	if err := RestoreJSONWithOptions(backup, dst, BackupOptions{EncryptionKey: key}); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptBackupDoesNotOverwriteDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.json")
	backup := filepath.Join(dir, "backup.json")
	dst := filepath.Join(dir, "destination.json")
	if err := os.WriteFile(src, []byte(`{"valid":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := BackupJSON(src, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(`{"existing":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	var envelope backupEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.StdEncoding.DecodeString(envelope.Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload[0] ^= 1
	envelope.Payload = base64.StdEncoding.EncodeToString(payload)
	tampered, _ := json.Marshal(envelope)
	if err := os.WriteFile(backup, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreJSON(backup, dst); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("restore error = %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != `{"existing":true}` {
		t.Fatalf("destination was overwritten: %s err=%v", got, err)
	}
}

func TestRestoreSupportsLegacyRawJSONBackup(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy.json")
	dst := filepath.Join(dir, "nested", "restored.json")
	if err := os.WriteFile(legacy, []byte(`{"legacy":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreJSON(legacy, dst); err != nil {
		t.Fatal(err)
	}
}
