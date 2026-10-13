package config

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"time"

	"fiatless/internal/apiauth"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sethvargo/go-envconfig"
)

type Mode string

const (
	ModeTestnet Mode = "testnet"
	ModeMainnet Mode = "mainnet"
)

type Config struct {
	Port       string           `env:"PORT, default=8080"`
	Database   DatabaseConfig   `env:", prefix=DATABASE_"`
	Mode       Mode             `env:"MODE, default=testnet"`
	APIAuth    APIAuthConfig    `env:", prefix=API_AUTH_"`
	Webhooks   WebhookConfig    `env:", prefix=WEBHOOK_"`
	DynamicEVM DynamicEVMConfig `env:", prefix=EVM_DYNAMIC_"`
	Rates      RatesConfig      `env:", prefix=RATES_"`
}

const (
	DynamicEVMAdmissionTimeout = 15 * time.Second
	DynamicEVMMaxNetworks      = 32
)

// The catalog JSON holds public metadata and secret env-var NAMES only, never the secrets.
type DynamicEVMConfig struct {
	SignerProfilesJSON  string `env:"SIGNER_PROFILES_JSON"`
	NodeProfilesJSON    string `env:"NODE_PROFILES_JSON"`
	IndexerProfilesJSON string `env:"INDEXER_PROFILES_JSON"`
	AllowPrivateRPC     bool   `env:"ALLOW_PRIVATE_RPC, default=false"`
}

// Hashed keys only; there is no disabled mode and no built-in credential.
type APIAuthConfig struct {
	KeysJSON string `env:"KEYS_JSON"`
}

func (c APIAuthConfig) Validate() error {
	_, err := apiauth.NewVerifier(c.KeysJSON)
	return err
}

const (
	// WebhookRequestTimeout must stay shorter than WebhookLeaseDuration.
	WebhookRequestTimeout = 10 * time.Second
	WebhookLeaseDuration  = 2 * time.Minute
)

// An empty SigningKey disables delivery, which only testnet allows; AllowPrivateEndpoints is for local development only.
type WebhookConfig struct {
	SigningKey            string `env:"SIGNING_KEY"`
	AllowPrivateEndpoints bool   `env:"ALLOW_PRIVATE_ENDPOINTS, default=false"`
}

func (c WebhookConfig) Enabled() bool { return c.SigningKey != "" }

// Valid only after Validate has passed.
func (c WebhookConfig) DecodedSigningKey() ([]byte, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("webhook delivery is not configured")
	}
	return base64.RawURLEncoding.Strict().DecodeString(c.SigningKey)
}

func (c WebhookConfig) Validate(mode Mode) error {
	if mode == ModeMainnet && c.AllowPrivateEndpoints {
		return fmt.Errorf("WEBHOOK_ALLOW_PRIVATE_ENDPOINTS must be false on mainnet")
	}
	if !c.Enabled() && mode == ModeMainnet {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY is required on mainnet: without it no webhook is delivered, " +
			"so merchants hear of no payment or payout; set it to an unpadded base64url secret of at least 32 bytes")
	}
	if !c.Enabled() {
		return nil
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(c.SigningKey)
	if err != nil || len(key) < 32 {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY must be an unpadded base64url-encoded secret of at least 32 bytes")
	}
	return nil
}

type DatabaseConfig struct {
	DSN      string `env:"DSN"`
	Host     string `env:"HOST, default=localhost"`
	User     string `env:"USER, default=fiatless_runtime"`
	Password string `env:"PASSWORD"`
	Name     string `env:"NAME, default=fiatless"`
	Port     string `env:"PORT, default=5432"`
	SSLMode  string `env:"SSLMODE, default=verify-full"`
	TimeZone string `env:"TIMEZONE, default=UTC"`
}

const runtimeDatabaseRole = "fiatless_runtime"

func (c DatabaseConfig) Validate(mode Mode) error {
	parsed, err := pgconn.ParseConfig(c.ConnectionString())
	if err != nil {
		return fmt.Errorf("database connection configuration is invalid")
	}
	if parsed.User != runtimeDatabaseRole {
		return fmt.Errorf("DATABASE_USER/DSN user must be %q", runtimeDatabaseRole)
	}
	if mode != ModeMainnet {
		return nil
	}
	if !verifiedDatabaseTLS(parsed.TLSConfig) {
		return fmt.Errorf("mainnet database connection must use sslmode=verify-full")
	}
	for _, fallback := range parsed.Fallbacks {
		if !verifiedDatabaseTLS(fallback.TLSConfig) {
			return fmt.Errorf("mainnet database connection fallbacks must use sslmode=verify-full")
		}
	}
	return nil
}

func verifiedDatabaseTLS(config *tls.Config) bool {
	return config != nil && !config.InsecureSkipVerify && config.ServerName != ""
}

func (c DatabaseConfig) ConnectionString() string {
	if c.DSN != "" {
		return c.DSN
	}
	return fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s TimeZone=%s",
		c.Host,
		c.User,
		c.Password,
		c.Name,
		c.Port,
		c.SSLMode,
		c.TimeZone,
	)
}

func LoadConfig() (*Config, error) {
	var c Config
	if err := envconfig.Process(context.Background(), &c); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// An unknown MODE must never fall back to testnet behaviour.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeTestnet, ModeMainnet:
	default:
		return fmt.Errorf("validate mode: MODE must be %q or %q, got %q", ModeTestnet, ModeMainnet, c.Mode)
	}
	if err := c.Database.Validate(c.Mode); err != nil {
		return fmt.Errorf("validate database config: %w", err)
	}
	if err := c.APIAuth.Validate(); err != nil {
		return fmt.Errorf("validate API auth config: %w", err)
	}
	if err := c.Webhooks.Validate(c.Mode); err != nil {
		return fmt.Errorf("validate webhook config: %w", err)
	}
	if err := c.Rates.Validate(); err != nil {
		return fmt.Errorf("validate rates config: %w", err)
	}
	return nil
}
