package config

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// pgconn's own text quotes the connection string, password included, so a refusal names the setting instead.
func TestAnUnparsableDatabaseDSNIsNamedWithoutItsValue(t *testing.T) {
	for _, dsn := range []string{
		"host=db password=hunter2 user",
		"postgres://fiatless_runtime:hunter2@db:54x32/fiatless?sslmode=verify-full",
		"postgres://fiatless_runtime:hunter2@db/fiatless?sslmode=verify-fll",
	} {
		err := (DatabaseConfig{DSN: dsn}).Validate()
		if err == nil || !strings.Contains(err.Error(), "DATABASE_DSN is not a PostgreSQL connection string") ||
			strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%s: %v, want a refusal naming DATABASE_DSN without the password", dsn, err)
		}
	}
}

// The reference's placeholders are no endpoint: rendered literally, Tron history fails on every attempt.
func TestASettingThatStillHoldsTheReferencePlaceholderIsRefused(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	t.Setenv("API_AUTH_KEYS_JSON", `[{"id":"test","sha256":"`+hex.EncodeToString(digest[:])+`","scopes":["ledger:read"]}]`)
	t.Setenv("WEBHOOK_SIGNING_KEY", strings.Repeat("A", 43))
	t.Setenv("DATABASE_DSN", "postgres://fiatless_runtime@db.example.internal/fiatless?sslmode=verify-full")
	for _, mode := range []Mode{ModeTestnet, ModeMainnet} {
		t.Setenv("MODE", string(mode))
		t.Setenv("TRONSCAN_BASE_URL", "https://REPLACE-WITH-OPERATOR-TRONSCAN-COMPATIBLE-ENDPOINT")
		t.Setenv("BSC_NODE_URL", "https://replace-with-operator-bsc-rpc/v3/path-secret")
		_, err := LoadConfig()
		if err == nil || !strings.Contains(err.Error(), "BSC_NODE_URL, TRONSCAN_BASE_URL") ||
			!strings.Contains(err.Error(), "REPLACE-WITH-OPERATOR") || strings.Contains(err.Error(), "path-secret") ||
			!strings.Contains(err.Error(), "recreate the api with the new environment") {
			t.Fatalf("%s with two placeholders: %v, want both settings named, no value and the recreate step", mode, err)
		}
		t.Setenv("TRONSCAN_BASE_URL", "https://apilist.tronscanapi.com")
		t.Setenv("BSC_NODE_URL", "")
		if _, err := LoadConfig(); err != nil {
			t.Fatalf("%s with the placeholders replaced or emptied: %v", mode, err)
		}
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

func TestConfigValidateMode(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	auth := APIAuthConfig{KeysJSON: `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`}

	for _, mode := range []Mode{ModeTestnet, ModeMainnet} {
		database := DatabaseConfig{
			DSN: "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full",
		}
		if err := (Config{
			Mode: mode, Database: database, APIAuth: auth,
			Webhooks: validWebhookConfig(),
		}).Validate(); err != nil {
			t.Fatalf("Validate(%q): %v", mode, err)
		}
		// One TLS rule on every network.
		database.DSN = "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=disable"
		err := (Config{Mode: mode, Database: database, APIAuth: auth, Webhooks: validWebhookConfig()}).Validate()
		if err == nil || !strings.Contains(err.Error(), "must use sslmode=verify-full") {
			t.Fatalf("Validate(%q) with a plaintext database = %v, want verify-full required", mode, err)
		}
	}
	err := (Config{
		Mode: Mode("production"), APIAuth: auth,
		Webhooks: validWebhookConfig(),
	}).Validate()
	if err == nil || !strings.Contains(err.Error(), "MODE") {
		t.Fatalf("Validate(invalid mode) = %v, want MODE error", err)
	}
}

// The server logs its address as it starts: a PORT that is no port is refused first, named without its value.
func TestAPortThatIsNoPortIsRefusedByName(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	auth := APIAuthConfig{KeysJSON: `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`}
	for port, refused := range map[string]bool{
		"8080": false, "1": false, "65535": false, "0": false, "65536": true, "-1": true,
		"zz25pastedkey": true, "839104729384710293847561029384": true,
	} {
		err := (Config{
			Port: port, Mode: ModeTestnet, APIAuth: auth, Webhooks: validWebhookConfig(),
			Database: DatabaseConfig{DSN: "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full"},
		}).Validate()
		if (err != nil) != refused || err != nil &&
			(!strings.Contains(err.Error(), "PORT is not a port number") || strings.Contains(err.Error(), port)) {
			t.Errorf("PORT=%s: %v, want refused %t, naming PORT without its value", port, err, refused)
		}
	}
}

func TestDatabaseConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		dsn     string
		wantErr string
	}{
		{
			name:    "missing",
			wantErr: "DATABASE_DSN is required",
		},
		{
			name:    "legacy shared role",
			dsn:     "postgres://fiatless:fiatless@localhost/fiatless?sslmode=verify-full",
			wantErr: "fiatless_runtime",
		},
		{
			name:    "plaintext, a local host's too",
			dsn:     "postgres://fiatless_runtime:secret@localhost/fiatless?sslmode=disable",
			wantErr: "must use sslmode=verify-full",
		},
		{
			name:    "unverified TLS",
			dsn:     "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=require",
			wantErr: "must use sslmode=verify-full",
		},
		{
			name:    "a CA without the host name",
			dsn:     "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-ca",
			wantErr: "must use sslmode=verify-full",
		},
		{
			name: "verified TLS",
			dsn:  "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full",
		},
		{
			name: "a unix socket, which never leaves the host",
			dsn:  "host=/var/run/postgresql user=fiatless_runtime dbname=fiatless sslmode=disable",
		},
		{
			name:    "a plaintext fallback behind a unix socket",
			dsn:     "host=/var/run/postgresql,db.example.com user=fiatless_runtime dbname=fiatless sslmode=disable",
			wantErr: "fallbacks must use sslmode=verify-full",
		},
		{
			name:    "malformed DSN",
			dsn:     "postgres://%zz",
			wantErr: "DATABASE_DSN is not a PostgreSQL connection string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (DatabaseConfig{DSN: tt.dsn}).Validate()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func validWebhookConfig() WebhookConfig {
	return WebhookConfig{SigningKey: strings.Repeat("A", 43)}
}

// No key means no delivery: merchants would hear of nothing. One rule on every network.
func TestEveryNetworkNeedsAWebhookSigningKey(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	auth := APIAuthConfig{KeysJSON: `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`}
	for _, mode := range []Mode{ModeTestnet, ModeMainnet} {
		err := (Config{Mode: mode, APIAuth: auth,
			Database: DatabaseConfig{DSN: "postgres://fiatless_runtime:secret@db.example.com/fiatless?sslmode=verify-full"},
		}).Validate()
		if err == nil || !strings.Contains(err.Error(), "WEBHOOK_SIGNING_KEY is required") {
			t.Fatalf("%s without a key: %v, want the named refusal", mode, err)
		}
	}
	short := WebhookConfig{SigningKey: strings.Repeat("A", 42)}
	if err := short.Validate(); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Fatalf("a 31-byte key: %v, want the length refusal", err)
	}
	if err := validWebhookConfig().Validate(); err != nil {
		t.Fatalf("a 32-byte key: %v", err)
	}
}

func TestLoadConfigRejectsUnknownMode(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	t.Setenv("MODE", "production")
	t.Setenv("API_AUTH_KEYS_JSON", `[{"id":"test","sha256":"`+hex.EncodeToString(digest[:])+`","scopes":["ledger:read"]}]`)

	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "MODE") {
		t.Fatalf("LoadConfig() = %v, want MODE error", err)
	}
}
