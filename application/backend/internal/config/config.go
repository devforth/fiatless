package config

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sethvargo/go-envconfig"
)

type Mode string

const (
	ModeTestnet Mode = "testnet"
	ModeMainnet Mode = "mainnet"
)

type Config struct {
	Port     string         `env:"PORT, default=8080"`
	Database DatabaseConfig `env:", prefix=DATABASE_"`
	Mode     Mode           `env:"MODE, default=testnet"`
	APIAuth  APIAuthConfig  `env:", prefix=API_AUTH_"`
	Webhooks WebhookConfig  `env:", prefix=WEBHOOK_"`
	Rates    RatesConfig    `env:", prefix=RATES_"`
	// A confirmed customer payment waits at the customer's address, unswept, until the shop answers for it.
	HoldPayments bool `env:"HOLD_PAYMENTS, default=false"`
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

// Every network needs the key; which webhook endpoints may be private is the operator's setting in the database.
type WebhookConfig struct {
	SigningKey string `env:"SIGNING_KEY"`
}

// Valid only after Validate has passed.
func (c WebhookConfig) DecodedSigningKey() ([]byte, error) {
	return base64.RawURLEncoding.Strict().DecodeString(c.SigningKey)
}

func (c WebhookConfig) Validate() error {
	if c.SigningKey == "" {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY is required: without it no webhook is delivered, " +
			"so merchants hear of no payment or payout; set it to an unpadded base64url secret of at least 32 bytes")
	}
	key, err := c.DecodedSigningKey()
	if err != nil || len(key) < 32 {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY must be an unpadded base64url-encoded secret of at least 32 bytes")
	}
	return nil
}

type DatabaseConfig struct {
	DSN string `env:"DSN"`
}

const runtimeDatabaseRole = "fiatless_runtime"

func (c DatabaseConfig) Validate() error {
	// pgconn reads an empty string as its own defaults and the PG variables.
	if c.DSN == "" {
		return errors.New("DATABASE_DSN is required: set it to the api's connection as fiatless_runtime, such as " +
			"postgres://fiatless_runtime@<host>:5432/fiatless?sslmode=verify-full&passfile=<path>")
	}
	parsed, err := pgconn.ParseConfig(c.DSN)
	if err != nil {
		// Never pgconn's text: it quotes the connection string, password included.
		var file *fs.PathError
		switch {
		case errors.As(err, &file):
			return fmt.Errorf("DATABASE_DSN names a TLS file (sslrootcert, sslcert or sslkey) the api cannot read "+
				"(%v): mount it into the api container and correct its path in the DSN", file.Err)
		// pgconn's own words: it has no error value for this.
		case strings.Contains(err.Error(), "unable to add CA to cert pool"):
			return errors.New("DATABASE_DSN's sslrootcert names a file that holds no PEM certificate: give it your " +
				"database provider's CA bundle")
		}
		return errors.New("DATABASE_DSN is not a PostgreSQL connection string: write it as a postgres:// URL, " +
			"or as key=value pairs with any value holding a space, a quote or a backslash in single quotes; " +
			"a password can stay out of it, in the file passfile= names")
	}
	if parsed.User != runtimeDatabaseRole {
		return fmt.Errorf("DATABASE_DSN's user must be %q", runtimeDatabaseRole)
	}
	if !verifiedDatabaseTLS(parsed.Host, parsed.Port, parsed.TLSConfig) {
		return fmt.Errorf("the database connection must use sslmode=verify-full, or a unix socket")
	}
	for _, fallback := range parsed.Fallbacks {
		if !verifiedDatabaseTLS(fallback.Host, fallback.Port, fallback.TLSConfig) {
			return fmt.Errorf("the database connection fallbacks must use sslmode=verify-full, or a unix socket")
		}
	}
	return nil
}

// A unix socket never leaves the host, so it needs no TLS.
func verifiedDatabaseTLS(host string, port uint16, config *tls.Config) bool {
	if network, _ := pgconn.NetworkAddress(host, port); network == "unix" {
		return true
	}
	return config != nil && !config.InsecureSkipVerify && config.ServerName != ""
}

// A setting whose name ends in one of these holds a secret or an endpoint; the console's secretFiles.ts lists the same.
var secretFileSuffixes = []string{"PASSWORD", "PASSPHRASE", "SECRET", "MNEMONIC", "API_KEY", "KEYS_JSON",
	"HMAC_KEY", "SIGNING_KEY", "TOKEN", "DSN", "_URL"}

// NAME_FILE names a file holding secret setting NAME, out of docker inspect; errors never show a path or value.
// The api reads them at its start, the migrate job before it connects.
func ReadSecretFiles() error {
	for _, entry := range os.Environ() {
		key, path, _ := strings.Cut(entry, "=")
		name, isFile := strings.CutSuffix(key, "_FILE")
		if !isFile || path == "" ||
			!slices.ContainsFunc(secretFileSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) }) {
			continue
		}
		if os.Getenv(name) != "" {
			return fmt.Errorf("%s and %s are both set: keep one; the file keeps the value out of the container's "+
				"environment", name, key)
		}
		raw, refused, err := readSecretFile(path)
		if err != nil {
			if file, ok := errors.AsType[*fs.PathError](err); ok {
				err = file.Err
			}
			return fmt.Errorf("%s names a file fiatless cannot read (%v): mount it into the container at that "+
				"path, readable by the user fiatless runs as", key, err)
		}
		if refused != "" {
			return fmt.Errorf("%s names %s: mount the file that holds %s's value (a regular file of at most 64 KiB) "+
				"at that path", key, refused, name)
		}
		// A file written with echo ends in a line break the setting never had.
		value := strings.TrimRight(string(raw), "\r\n")
		if value == "" {
			return fmt.Errorf("%s names an empty file: write %s's value into it", key, name)
		}
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("set %s from %s: %w", name, key, err)
		}
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("unset %s: %w", key, err)
		}
	}
	return nil
}

const maxSecretFileSize = 64 << 10

// Opened without waiting (a FIFO waits for a writer) and read only as a regular file of at most 64 KiB: a FIFO or a
// device would hang startup or read without end. refused names what the path is instead.
func readSecretFile(path string) (raw []byte, refused string, err error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	switch mode := info.Mode(); {
	case mode.IsDir():
		return nil, "a directory", nil
	case mode&fs.ModeNamedPipe != 0:
		return nil, "a named pipe", nil
	case mode&fs.ModeDevice != 0:
		return nil, "a device", nil
	case !mode.IsRegular():
		return nil, "a socket or another special file", nil
	}
	if raw, err = io.ReadAll(io.LimitReader(file, maxSecretFileSize+1)); err == nil && len(raw) > maxSecretFileSize {
		return nil, "a file larger than 64 KiB", nil
	}
	return raw, "", err
}

// go-envconfig's error names the Go field and quotes the value, which may be a key pasted into the wrong setting:
// name the setting being read when it failed, and its form.
func ReadSettings(ctx context.Context, target any) error {
	var setting string
	lookup := envconfig.LookuperFunc(func(key string) (string, bool) {
		setting = key
		return os.LookupEnv(key)
	})
	err := envconfig.ProcessWith(ctx, &envconfig.Config{Target: target, Lookuper: lookup})
	if err == nil {
		return nil
	}
	form := map[string]string{"ParseBool": "true or false", "ParseFloat": "a number", "ParseInt": "a whole number",
		"ParseUint": "a whole number of zero or more"}
	want := "in the form production.env.reference gives"
	var number *strconv.NumError
	switch {
	case errors.As(err, &number) && errors.Is(number.Err, strconv.ErrRange):
		want = "a number in its range"
	case errors.As(err, &number) && form[number.Func] != "":
		want = form[number.Func]
	case strings.Contains(err.Error(), ": time: "):
		want = "a duration such as 30s or 5m"
	}
	return fmt.Errorf("%s is not %s", setting, want)
}

func LoadConfig() (*Config, error) {
	if err := ReadSecretFiles(); err != nil {
		return nil, err
	}
	var c Config
	if err := ReadSettings(context.Background(), &c); err != nil {
		return nil, err
	}
	if err := refuseReferencePlaceholders(os.Environ()); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// production.env.reference marks each value the operator supplies; left in, it is no endpoint at all.
const referencePlaceholder = "REPLACE-WITH-OPERATOR"

// Names only: a value can carry a provider key.
func refuseReferencePlaceholders(environ []string) error {
	var held []string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if strings.Contains(strings.ToUpper(value), referencePlaceholder) {
			held = append(held, name)
		}
	}
	if len(held) == 0 {
		return nil
	}
	slices.Sort(held)
	return fmt.Errorf("no process starts while a setting still holds production.env.reference's %s placeholder: %s; "+
		"set each to your own value, or empty the settings of a network you do not run, and recreate the api with "+
		"the new environment "+
		"(https://fiatless.devforth.io/operate/install/configuration#placeholders)", referencePlaceholder, strings.Join(held, ", "))
}

// An unknown MODE must never fall back to testnet behaviour.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeTestnet, ModeMainnet:
	default:
		return fmt.Errorf("validate mode: MODE must be %q or %q", ModeTestnet, ModeMainnet)
	}
	// Before "server started" logs it: what was pasted here may be a key.
	if port, err := strconv.Atoi(c.Port); c.Port != "" && (err != nil || port < 0 || port > 65535) {
		return errors.New("validate server config: PORT is not a port number from 0 to 65535: correct it and " +
			"recreate the api with the new environment")
	}
	if err := c.Database.Validate(); err != nil {
		return fmt.Errorf("validate database config: %w", err)
	}
	if err := c.APIAuth.Validate(); err != nil {
		return fmt.Errorf("validate API auth config: %w", err)
	}
	if err := c.Webhooks.Validate(); err != nil {
		return fmt.Errorf("validate webhook config: %w", err)
	}
	return nil
}
