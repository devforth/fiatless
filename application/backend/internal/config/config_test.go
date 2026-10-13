package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/sethvargo/go-envconfig"
)

func TestDatabaseConfigConnectionStringDefaults(t *testing.T) {
	cfg := loadConfigFromMap(t, nil)

	want := "host=localhost user=fiatless_runtime password= dbname=fiatless port=5432 sslmode=verify-full TimeZone=UTC"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func TestAPIAuthConfigValidation(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	valid := `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`

	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "missing", wantErr: "required"},
		{name: "invalid", raw: `[{"id":"test"}]`, wantErr: "sha256"},
		{name: "valid", raw: valid},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (APIAuthConfig{KeysJSON: tt.raw}).Validate()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDatabaseConfigConnectionStringUsesDSNOverride(t *testing.T) {
	cfg := loadConfigFromMap(t, map[string]string{
		"DATABASE_DSN": "host=db user=custom password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv",
	})

	want := "host=db user=custom password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func TestDatabaseConfigConnectionStringUsesGranularEnv(t *testing.T) {
	cfg := loadConfigFromMap(t, map[string]string{
		"DATABASE_HOST":     "db",
		"DATABASE_USER":     "app",
		"DATABASE_PASSWORD": "secret",
		"DATABASE_NAME":     "payments",
		"DATABASE_PORT":     "5433",
		"DATABASE_SSLMODE":  "require",
		"DATABASE_TIMEZONE": "Europe/Kyiv",
	})

	want := "host=db user=app password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func TestConfigValidateMode(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	auth := APIAuthConfig{KeysJSON: `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`}

	for _, mode := range []Mode{ModeTestnet, ModeMainnet} {
		database := DatabaseConfig{
			DSN: "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=disable",
		}
		if mode == ModeMainnet {
			database.DSN = "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full"
		}
		if err := (Config{
			Mode: mode, Database: database, APIAuth: auth,
			Webhooks:   validWebhookConfig(),
			DynamicEVM: validDynamicEVMConfig(),
		}).Validate(); err != nil {
			t.Fatalf("Validate(%q): %v", mode, err)
		}
	}
	err := (Config{
		Mode: Mode("production"), APIAuth: auth,
		Webhooks: validWebhookConfig(), DynamicEVM: validDynamicEVMConfig(),
	}).Validate()
	if err == nil || !strings.Contains(err.Error(), "MODE") {
		t.Fatalf("Validate(invalid mode) = %v, want MODE error", err)
	}
}

func TestDatabaseConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		mode    Mode
		dsn     string
		wantErr string
	}{
		{
			name: "testnet runtime with local TLS exception",
			mode: ModeTestnet,
			dsn:  "postgres://fiatless_runtime:secret@localhost/fiatless?sslmode=disable",
		},
		{
			name:    "legacy shared role",
			mode:    ModeTestnet,
			dsn:     "postgres://fiatless:fiatless@localhost/fiatless?sslmode=disable",
			wantErr: "fiatless_runtime",
		},
		{
			name:    "mainnet plaintext",
			mode:    ModeMainnet,
			dsn:     "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=disable",
			wantErr: "verify-full",
		},
		{
			name:    "mainnet unverified TLS",
			mode:    ModeMainnet,
			dsn:     "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=require",
			wantErr: "verify-full",
		},
		{
			name: "mainnet verified TLS",
			mode: ModeMainnet,
			dsn:  "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full",
		},
		{
			name:    "malformed DSN",
			mode:    ModeTestnet,
			dsn:     "postgres://%zz",
			wantErr: "configuration is invalid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (DatabaseConfig{DSN: tt.dsn}).Validate(tt.mode)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDynamicEVMConfigEnvironmentAndDefaults(t *testing.T) {
	defaults := loadConfigFromMap(t, nil).DynamicEVM
	if defaults.AllowPrivateRPC {
		t.Fatal("private RPC must default to disabled")
	}

	cfg := loadConfigFromMap(t, map[string]string{
		"EVM_DYNAMIC_SIGNER_PROFILES_JSON":  `[{"id":"signer"}]`,
		"EVM_DYNAMIC_NODE_PROFILES_JSON":    `[{"id":"node"}]`,
		"EVM_DYNAMIC_INDEXER_PROFILES_JSON": `[{"id":"indexer"}]`,
		"EVM_DYNAMIC_ALLOW_PRIVATE_RPC":     "true",
	}).DynamicEVM
	if cfg.SignerProfilesJSON != `[{"id":"signer"}]` ||
		cfg.NodeProfilesJSON != `[{"id":"node"}]` ||
		cfg.IndexerProfilesJSON != `[{"id":"indexer"}]` {
		t.Fatalf("catalog environment mapping = %#v", cfg)
	}
	if !cfg.AllowPrivateRPC {
		t.Fatalf("dynamic EVM environment mapping = %#v", cfg)
	}
}

func validWebhookConfig() WebhookConfig {
	return WebhookConfig{SigningKey: strings.Repeat("A", 43)}
}

// No key means no delivery task: mainnet merchants would hear of nothing, as nile2 ran for 17 days.
func TestOnlyTestnetMayRunWithoutAWebhookSigningKey(t *testing.T) {
	if err := (WebhookConfig{}).Validate(ModeTestnet); err != nil {
		t.Fatalf("testnet without a key: %v, want it allowed", err)
	}
	err := (WebhookConfig{}).Validate(ModeMainnet)
	if err == nil || !strings.Contains(err.Error(), "WEBHOOK_SIGNING_KEY is required on mainnet") {
		t.Fatalf("mainnet without a key: %v, want the named refusal", err)
	}
	if err := validWebhookConfig().Validate(ModeMainnet); err != nil {
		t.Fatalf("mainnet with a key: %v", err)
	}
}

func validDynamicEVMConfig() DynamicEVMConfig { return DynamicEVMConfig{} }

func TestLoadConfigRejectsUnknownMode(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	t.Setenv("MODE", "production")
	t.Setenv("API_AUTH_KEYS_JSON", `[{"id":"test","sha256":"`+hex.EncodeToString(digest[:])+`","scopes":["ledger:read"]}]`)

	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "MODE") {
		t.Fatalf("LoadConfig() = %v, want MODE error", err)
	}
}

func loadConfigFromMap(t *testing.T, env map[string]string) Config {
	t.Helper()

	var cfg Config
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target:   &cfg,
		Lookuper: envconfig.MapLookuper(env),
	}); err != nil {
		t.Fatalf("process config: %v", err)
	}
	return cfg
}
