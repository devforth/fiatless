package config

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"strings"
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
	APICursor  APICursorConfig  `env:", prefix=API_CURSOR_"`
	Webhooks   WebhookConfig    `env:", prefix=WEBHOOK_"`
	DynamicEVM DynamicEVMConfig `env:", prefix=EVM_DYNAMIC_"`
}

const (
	defaultDynamicEVMAdmissionTimeout = 15 * time.Second
	maximumDynamicEVMAdmissionTimeout = 2 * time.Minute
	defaultDynamicEVMMaxNetworks      = 32
	maximumDynamicEVMMaxNetworks      = 256
	defaultAPICursorTTL               = 15 * time.Minute
	minimumAPICursorTTL               = time.Minute
	maximumAPICursorTTL               = 24 * time.Hour
)

// DynamicEVMConfig is the deployment-owned dynamic-network control plane.
// Catalog JSON stores public profile metadata and secret environment-variable
// names only; actual secret values are resolved by the selected runtime
// profiles. MODE remains Config.Mode's single process-wide source.
type DynamicEVMConfig struct {
	SignerProfilesJSON  string        `env:"SIGNER_PROFILES_JSON"`
	NodeProfilesJSON    string        `env:"NODE_PROFILES_JSON"`
	IndexerProfilesJSON string        `env:"INDEXER_PROFILES_JSON"`
	AllowPrivateRPC     bool          `env:"ALLOW_PRIVATE_RPC, default=false"`
	AdmissionTimeout    time.Duration `env:"ADMISSION_TIMEOUT, default=15s"`
	MaxNetworks         int           `env:"MAX_NETWORKS, default=32"`
}

// Validate bounds startup and Back Office admission work so an accidental
// deployment value cannot remove the timeout or admit an unbounded runtime set.
func (c DynamicEVMConfig) Validate() error {
	if c.AdmissionTimeout <= 0 || c.AdmissionTimeout > maximumDynamicEVMAdmissionTimeout {
		return fmt.Errorf(
			"EVM_DYNAMIC_ADMISSION_TIMEOUT must be positive and no greater than %s",
			maximumDynamicEVMAdmissionTimeout,
		)
	}
	if c.MaxNetworks <= 0 || c.MaxNetworks > maximumDynamicEVMMaxNetworks {
		return fmt.Errorf(
			"EVM_DYNAMIC_MAX_NETWORKS must be between 1 and %d",
			maximumDynamicEVMMaxNetworks,
		)
	}
	return nil
}

// APIAuthConfig contains only hashed bootstrap API credentials. KeysJSON is a
// JSON array of apiauth.KeyConfig values supplied through API_AUTH_KEYS_JSON.
// There is deliberately no disabled mode or built-in credential.
type APIAuthConfig struct {
	KeysJSON string `env:"KEYS_JSON"`
}

// Validate rejects an absent or unsafe API key set before the server starts.
func (c APIAuthConfig) Validate() error {
	_, err := apiauth.NewVerifier(c.KeysJSON)
	return err
}

// APICursorConfig owns the dedicated key used only to authenticate opaque
// public pagination cursors. The key is never reused as an API credential.
type APICursorConfig struct {
	KeyID   string        `env:"KEY_ID, default=v1"`
	HMACKey string        `env:"HMAC_KEY"`
	TTL     time.Duration `env:"TTL, default=15m"`
}

// Validate fails startup when cursor integrity would be unavailable or when a
// deployment could issue unreasonably short- or long-lived bearer state.
func (c APICursorConfig) Validate() error {
	if len(c.KeyID) < 1 || len(c.KeyID) > 32 {
		return fmt.Errorf("API_CURSOR_KEY_ID must contain 1 to 32 safe ASCII characters")
	}
	if strings.Trim(c.KeyID, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != "" {
		return fmt.Errorf("API_CURSOR_KEY_ID must contain only ASCII letters, digits, dot, underscore, or hyphen")
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(c.HMACKey)
	if err != nil || len(key) != 32 {
		return fmt.Errorf("API_CURSOR_HMAC_KEY must be an unpadded base64url-encoded 32-byte secret")
	}
	if c.TTL < minimumAPICursorTTL || c.TTL > maximumAPICursorTTL {
		return fmt.Errorf(
			"API_CURSOR_TTL must be between %s and %s",
			minimumAPICursorTTL,
			maximumAPICursorTTL,
		)
	}
	return nil
}

const (
	defaultWebhookRequestTimeout = 10 * time.Second
	maximumWebhookRequestTimeout = time.Minute
	defaultWebhookLeaseDuration  = 2 * time.Minute
	maximumWebhookLeaseDuration  = 15 * time.Minute
)

// WebhookConfig owns the deployment key from which every per-endpoint webhook
// secret is derived. Leaving SigningKey empty turns delivery off: no key means
// no signature can be produced, so the honest behavior is to refuse the feature
// rather than send unauthenticated callbacks.
//
// AllowPrivateEndpoints exists only for local development against a loopback
// receiver; in any shared deployment it must stay false so a registered
// endpoint cannot be pointed at internal address space.
type WebhookConfig struct {
	SigningKey            string        `env:"SIGNING_KEY"`
	RequestTimeout        time.Duration `env:"REQUEST_TIMEOUT, default=10s"`
	LeaseDuration         time.Duration `env:"LEASE_DURATION, default=2m"`
	AllowPrivateEndpoints bool          `env:"ALLOW_PRIVATE_ENDPOINTS, default=false"`
}

// Enabled reports whether this deployment can sign and deliver webhooks.
func (c WebhookConfig) Enabled() bool { return c.SigningKey != "" }

// DecodedSigningKey returns the raw key material. It is only valid once
// Validate has passed.
func (c WebhookConfig) DecodedSigningKey() ([]byte, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("webhook delivery is not configured")
	}
	return base64.RawURLEncoding.Strict().DecodeString(c.SigningKey)
}

// Validate keeps an unusable webhook configuration from reaching startup: a key
// that cannot sign, a timeout that cannot complete inside its own lease, or a
// private-endpoint allowance on mainnet.
func (c WebhookConfig) Validate(mode Mode) error {
	if c.RequestTimeout <= 0 || c.RequestTimeout > maximumWebhookRequestTimeout {
		return fmt.Errorf("WEBHOOK_REQUEST_TIMEOUT must be positive and no greater than %s",
			maximumWebhookRequestTimeout)
	}
	if c.LeaseDuration <= 0 || c.LeaseDuration > maximumWebhookLeaseDuration {
		return fmt.Errorf("WEBHOOK_LEASE_DURATION must be positive and no greater than %s",
			maximumWebhookLeaseDuration)
	}
	if c.RequestTimeout >= c.LeaseDuration {
		return fmt.Errorf("WEBHOOK_REQUEST_TIMEOUT must be shorter than WEBHOOK_LEASE_DURATION")
	}
	if mode == ModeMainnet && c.AllowPrivateEndpoints {
		return fmt.Errorf("WEBHOOK_ALLOW_PRIVATE_ENDPOINTS must be false on mainnet")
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

// Validate makes the API identity and mainnet transport fail closed before a
// connection is attempted. Passwordless certificate/IAM/peer authentication
// remains valid, but the known legacy shared-owner credential is never a
// default and no DSN may select a role other than the fixed runtime identity.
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

// Validate rejects ambiguous environment selection and unsafe authentication
// before any database connection, migration, or chain initialization can
// write state. An unknown MODE must never inherit testnet behavior.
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
	if err := c.APICursor.Validate(); err != nil {
		return fmt.Errorf("validate API cursor config: %w", err)
	}
	if err := c.Webhooks.Validate(c.Mode); err != nil {
		return fmt.Errorf("validate webhook config: %w", err)
	}
	if err := c.DynamicEVM.Validate(); err != nil {
		return fmt.Errorf("validate dynamic EVM config: %w", err)
	}
	return nil
}
