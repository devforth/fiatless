package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
)

func TestNewRejectsDynamicEVMProfileCatalogBeforeDatabaseAccess(t *testing.T) {
	digest := sha256.Sum256([]byte("app-config-test-secret"))
	cfg := &config.Config{
		Mode: config.ModeTestnet,
		APIAuth: config.APIAuthConfig{KeysJSON: `[{"id":"test","project_id":"00000000-0000-0000-0000-000000000001","sha256":"` +
			hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`},
		APICursor: config.APICursorConfig{
			KeyID:   "test-v1",
			HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
			TTL:     15 * time.Minute,
		},
		Webhooks: config.WebhookConfig{
			RequestTimeout: 10 * time.Second,
			LeaseDuration:  2 * time.Minute,
		},
		DynamicEVM: config.DynamicEVMConfig{
			SignerProfilesJSON: `{}`,
			AdmissionTimeout:   15 * time.Second,
			MaxNetworks:        32,
		},
		Database: config.DatabaseConfig{
			DSN: "postgres://fiatless_runtime:secret@127.0.0.1:1/fiatless?sslmode=disable",
		},
	}

	_, err := New(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "parse dynamic EVM profile catalog") {
		t.Fatalf("New() error = %v, want catalog parse error before database access", err)
	}
}

func TestNewRejectsNilConfig(t *testing.T) {
	_, err := New(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "config is required") {
		t.Fatalf("New(nil) error = %v, want required config error", err)
	}
}
