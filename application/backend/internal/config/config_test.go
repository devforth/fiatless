package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sethvargo/go-envconfig"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"fiatless/internal/db"
	"fiatless/internal/testutil"
)

// The process's own path: DATABASE_ settings, then gorm's driver, which reads TimeZone from the string itself.
func TestTheDatabaseSettingsConnectWithAGeneratedPassword(t *testing.T) {
	testutil.NeedsPostgres(t)
	// gorm takes the first timezone= anywhere in the string, a password's included.
	const password = `gen pass'w"rd\#=1\ timezone=Mars&`
	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, testutil.PostgresImage,
		tcpostgres.WithDatabase("fiatless"), tcpostgres.WithUsername(runtimeDatabaseRole),
		tcpostgres.WithPassword(password),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	relay, caFile := testutil.PostgresTLSRelay(t, net.JoinHostPort(host, port.Port()))
	relayHost, relayPort, _ := net.SplitHostPort(relay)
	cfg := loadConfigFromMap(t, map[string]string{
		"DATABASE_HOST": relayHost, "DATABASE_PORT": relayPort, "DATABASE_PASSWORD": password,
		"DATABASE_SSLROOTCERT": caFile,
	})
	if err := cfg.Database.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	connect, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	handle, err := db.Connect(connect, cfg.Database.ConnectionString())
	if err != nil {
		t.Fatalf("connect with the generated password: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := handle.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	var session struct{ User, Zone string }
	if err := handle.Raw("SELECT current_user AS user, current_setting('TimeZone') AS zone").
		Scan(&session).Error; err != nil || session.User != runtimeDatabaseRole || session.Zone != "UTC" {
		t.Fatalf("session %+v (%v), want %s in UTC", session, err, runtimeDatabaseRole)
	}
}

func TestDatabaseConfigConnectionStringDefaults(t *testing.T) {
	cfg := loadConfigFromMap(t, nil)

	want := "TimeZone=UTC host='localhost' user='fiatless_runtime' password='' dbname='fiatless' port='5432' sslmode='verify-full'"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

// A generated password may hold a space, a quote or a backslash; each must reach Postgres as written.
func TestADatabasePasswordReachesPostgresAsWritten(t *testing.T) {
	for _, password := range []string{
		"", "plainPassw0rd", "with space", `back\slash`, `quote'inside`, `'leading-quote`, "equals=sign",
		"hash#sign", `trailing\`, "dollar$sign", `\' mixed '\`, " padded ", "tab\tthere",
	} {
		cfg := loadConfigFromMap(t, map[string]string{
			"DATABASE_HOST": "db.example.internal", "DATABASE_PASSWORD": password,
		})
		if err := cfg.Database.Validate(); err != nil {
			t.Fatalf("password %q is refused: %v", password, err)
		}
		parsed, err := pgconn.ParseConfig(cfg.Database.ConnectionString())
		if err != nil {
			t.Fatalf("password %q: the connection does not parse: %v", password, err)
		}
		if parsed.Password != password || parsed.Database != "fiatless" || parsed.User != "fiatless_runtime" ||
			parsed.Host != "db.example.internal" || parsed.Port != 5432 {
			t.Fatalf("password %q reaches Postgres as %q, database %q, user %q, host %q, port %d",
				password, parsed.Password, parsed.Database, parsed.User, parsed.Host, parsed.Port)
		}
	}
}

// pgconn's own text quotes the connection string, password included, so a refusal names the setting instead.
func TestAnUnparsableDatabaseSettingIsNamedWithoutItsValue(t *testing.T) {
	for setting, database := range map[string]DatabaseConfig{
		"DATABASE_DSN": {DSN: "host=db password=hunter2 user"},
		"DATABASE_PORT": {Host: "db", User: runtimeDatabaseRole, Password: "hunter2", Name: "fiatless",
			Port: "54x32", SSLMode: "verify-full"},
		"DATABASE_SSLMODE": {Host: "db", User: runtimeDatabaseRole, Password: "hunter2", Name: "fiatless",
			Port: "5432", SSLMode: "verify-fll"},
	} {
		err := database.Validate()
		if err == nil || !strings.Contains(err.Error(), setting) || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%s: %v, want a refusal naming %s without the password", setting, err, setting)
		}
	}
}

// The reference's placeholders are no endpoint: rendered literally, Tron history fails on every attempt.
func TestASettingThatStillHoldsTheReferencePlaceholderIsRefused(t *testing.T) {
	digest := sha256.Sum256([]byte("test-secret"))
	t.Setenv("API_AUTH_KEYS_JSON", `[{"id":"test","sha256":"`+hex.EncodeToString(digest[:])+`","scopes":["ledger:read"]}]`)
	t.Setenv("WEBHOOK_SIGNING_KEY", strings.Repeat("A", 43))
	t.Setenv("DATABASE_DSN", "")
	t.Setenv("DATABASE_HOST", "db.example.internal")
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

	// No time zone setting: a leftover DATABASE_TIMEZONE is ignored, and every session runs in UTC.
	want := "TimeZone=UTC host='db' user='app' password='secret' dbname='payments' port='5433' sslmode='require'"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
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
			Webhooks:   validWebhookConfig(),
			DynamicEVM: validDynamicEVMConfig(),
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
		Webhooks: validWebhookConfig(), DynamicEVM: validDynamicEVMConfig(),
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

func TestDynamicEVMConfigEnvironmentAndDefaults(t *testing.T) {
	defaults := loadConfigFromMap(t, nil).DynamicEVM
	if defaults.AllowPrivateEndpoints {
		t.Fatal("private endpoints must default to disabled")
	}
	// No alias: the old name is ignored, so private endpoints stay refused.
	if loadConfigFromMap(t, map[string]string{"EVM_DYNAMIC_ALLOW_PRIVATE_RPC": "true"}).DynamicEVM.AllowPrivateEndpoints {
		t.Fatal("EVM_DYNAMIC_ALLOW_PRIVATE_RPC still opens private endpoints")
	}

	cfg := loadConfigFromMap(t, map[string]string{
		"EVM_DYNAMIC_SIGNER_PROFILES_JSON":    `[{"id":"signer"}]`,
		"EVM_DYNAMIC_NODE_PROFILES_JSON":      `[{"id":"node"}]`,
		"EVM_DYNAMIC_INDEXER_PROFILES_JSON":   `[{"id":"indexer"}]`,
		"EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS": "true",
	}).DynamicEVM
	if cfg.SignerProfilesJSON != `[{"id":"signer"}]` ||
		cfg.NodeProfilesJSON != `[{"id":"node"}]` ||
		cfg.IndexerProfilesJSON != `[{"id":"indexer"}]` {
		t.Fatalf("catalog environment mapping = %#v", cfg)
	}
	if !cfg.AllowPrivateEndpoints {
		t.Fatalf("dynamic EVM environment mapping = %#v", cfg)
	}
}

func validWebhookConfig() WebhookConfig {
	return WebhookConfig{SigningKey: strings.Repeat("A", 43)}
}

// No key means no delivery: merchants would hear of nothing, as nile2 did for 17 days. One rule on every network.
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
