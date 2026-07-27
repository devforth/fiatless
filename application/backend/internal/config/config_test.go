package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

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
	valid := `[{"id":"test","project_id":"00000000-0000-0000-0000-000000000001","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`

	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "missing", wantErr: "required"},
		{name: "invalid", raw: `[{"id":"test","project_id":"00000000-0000-0000-0000-000000000001"}]`, wantErr: "sha256"},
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
	auth := APIAuthConfig{KeysJSON: `[{"id":"test","project_id":"00000000-0000-0000-0000-000000000001","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`}

	for _, mode := range []Mode{ModeTestnet, ModeMainnet} {
		database := DatabaseConfig{
			DSN: "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=disable",
		}
		if mode == ModeMainnet {
			database.DSN = "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full"
		}
		if err := (Config{
			Mode: mode, Database: database, APIAuth: auth,
			APICursor: validAPICursorConfig(), Webhooks: validWebhookConfig(),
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

func TestAPICursorConfigValidation(t *testing.T) {
	valid := validAPICursorConfig()
	tests := []struct {
		name    string
		mutate  func(*APICursorConfig)
		wantErr string
	}{
		{name: "valid", mutate: func(*APICursorConfig) {}},
		{name: "missing key", mutate: func(c *APICursorConfig) { c.HMACKey = "" }, wantErr: "HMAC_KEY"},
		{name: "padded key", mutate: func(c *APICursorConfig) { c.HMACKey += "=" }, wantErr: "HMAC_KEY"},
		{name: "short key", mutate: func(c *APICursorConfig) { c.HMACKey = "a2V5" }, wantErr: "HMAC_KEY"},
		{name: "unsafe key ID", mutate: func(c *APICursorConfig) { c.KeyID = "bad key" }, wantErr: "KEY_ID"},
		{name: "short TTL", mutate: func(c *APICursorConfig) { c.TTL = minimumAPICursorTTL - time.Nanosecond }, wantErr: "TTL"},
		{name: "long TTL", mutate: func(c *APICursorConfig) { c.TTL = maximumAPICursorTTL + time.Nanosecond }, wantErr: "TTL"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configuration := valid
			test.mutate(&configuration)
			err := configuration.Validate()
			if test.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("Validate() error = %v, want containing %q", err, test.wantErr)
			}
		})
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
	if defaults.AdmissionTimeout != defaultDynamicEVMAdmissionTimeout {
		t.Fatalf("default admission timeout = %s, want %s", defaults.AdmissionTimeout, defaultDynamicEVMAdmissionTimeout)
	}
	if defaults.MaxNetworks != defaultDynamicEVMMaxNetworks {
		t.Fatalf("default max networks = %d, want %d", defaults.MaxNetworks, defaultDynamicEVMMaxNetworks)
	}
	if defaults.AllowPrivateRPC {
		t.Fatal("private RPC must default to disabled")
	}

	cfg := loadConfigFromMap(t, map[string]string{
		"EVM_DYNAMIC_SIGNER_PROFILES_JSON":  `[{"id":"signer"}]`,
		"EVM_DYNAMIC_NODE_PROFILES_JSON":    `[{"id":"node"}]`,
		"EVM_DYNAMIC_INDEXER_PROFILES_JSON": `[{"id":"indexer"}]`,
		"EVM_DYNAMIC_ALLOW_PRIVATE_RPC":     "true",
		"EVM_DYNAMIC_ADMISSION_TIMEOUT":     "45s",
		"EVM_DYNAMIC_MAX_NETWORKS":          "64",
	}).DynamicEVM
	if cfg.SignerProfilesJSON != `[{"id":"signer"}]` ||
		cfg.NodeProfilesJSON != `[{"id":"node"}]` ||
		cfg.IndexerProfilesJSON != `[{"id":"indexer"}]` {
		t.Fatalf("catalog environment mapping = %#v", cfg)
	}
	if !cfg.AllowPrivateRPC || cfg.AdmissionTimeout != 45*time.Second || cfg.MaxNetworks != 64 {
		t.Fatalf("dynamic EVM environment mapping = %#v", cfg)
	}
}

func TestDynamicEVMConfigValidateBounds(t *testing.T) {
	tests := []struct {
		name string
		cfg  DynamicEVMConfig
	}{
		{name: "zero timeout", cfg: DynamicEVMConfig{MaxNetworks: 1}},
		{name: "negative timeout", cfg: DynamicEVMConfig{AdmissionTimeout: -time.Second, MaxNetworks: 1}},
		{name: "excessive timeout", cfg: DynamicEVMConfig{AdmissionTimeout: maximumDynamicEVMAdmissionTimeout + time.Nanosecond, MaxNetworks: 1}},
		{name: "zero network limit", cfg: DynamicEVMConfig{AdmissionTimeout: time.Second}},
		{name: "negative network limit", cfg: DynamicEVMConfig{AdmissionTimeout: time.Second, MaxNetworks: -1}},
		{name: "excessive network limit", cfg: DynamicEVMConfig{AdmissionTimeout: time.Second, MaxNetworks: maximumDynamicEVMMaxNetworks + 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%#v) succeeded, want error", tt.cfg)
			}
		})
	}
	if err := validDynamicEVMConfig().Validate(); err != nil {
		t.Fatalf("valid dynamic EVM config: %v", err)
	}
}

func validWebhookConfig() WebhookConfig {
	return WebhookConfig{
		RequestTimeout: defaultWebhookRequestTimeout,
		LeaseDuration:  defaultWebhookLeaseDuration,
	}
}

func validDynamicEVMConfig() DynamicEVMConfig {
	return DynamicEVMConfig{
		AdmissionTimeout: defaultDynamicEVMAdmissionTimeout,
		MaxNetworks:      defaultDynamicEVMMaxNetworks,
	}
}

func validAPICursorConfig() APICursorConfig {
	return APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     defaultAPICursorTTL,
	}
}

func TestLoadConfigRejectsUnknownMode(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	t.Setenv("MODE", "production")
	t.Setenv("API_AUTH_KEYS_JSON", `[{"id":"test","project_id":"00000000-0000-0000-0000-000000000001","sha256":"`+hex.EncodeToString(digest[:])+`","scopes":["ledger:read"]}]`)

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
