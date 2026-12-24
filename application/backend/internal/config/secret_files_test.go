package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// One env reference tells operators which settings take a _FILE twin, so the api and the console read the same names.
func TestTheConsoleReadsAFileForEveryNameTheAPIDoes(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "secretFiles.ts"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)const SECRET_SUFFIXES = \[(.*?)\];`).
		FindStringSubmatch(string(source))
	if block == nil {
		t.Fatal("secretFiles.ts no longer declares SECRET_SUFFIXES as this test reads it")
	}
	var console []string
	for _, quoted := range regexp.MustCompile(`"([A-Z_]+)"`).FindAllStringSubmatch(block[1], -1) {
		console = append(console, quoted[1])
	}
	if !slices.Equal(console, secretFileSuffixes) {
		t.Errorf("the console reads _FILE twins for names ending in %v, the api for %v", console, secretFileSuffixes)
	}
}

func writeSecretFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o400); err != nil {
		t.Fatal(err)
	}
	return path
}

// A secret setting comes from the file its _FILE twin names, so the value stays out of docker inspect.
func TestASecretSettingIsReadFromTheFileItsFileSettingNames(t *testing.T) {
	dir := t.TempDir()
	digest := sha256.Sum256([]byte("test-secret"))
	const dsn = "postgres://fiatless_runtime:hunter2@db.example.internal/fiatless?sslmode=verify-full"
	keys := `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`
	// Registered for restore: LoadConfig sets each name and unsets its _FILE twin.
	for _, name := range []string{"DATABASE_DSN", "API_AUTH_KEYS_JSON", "WEBHOOK_SIGNING_KEY",
		"ETHEREUM_WALLET_MNEMONIC", "TRON_NODE_ADDRESS"} {
		t.Setenv(name, "")
	}
	t.Setenv("MODE", string(ModeMainnet))
	t.Setenv("DATABASE_DSN_FILE", writeSecretFile(t, dir, "database-dsn", dsn+"\n"))
	t.Setenv("API_AUTH_KEYS_JSON_FILE", writeSecretFile(t, dir, "keys.json", keys+"\r\n"))
	t.Setenv("WEBHOOK_SIGNING_KEY_FILE", writeSecretFile(t, dir, "webhook", strings.Repeat("A", 43)))
	// Read later, by the chain's own envconfig pass, so it must land in the environment itself.
	t.Setenv("ETHEREUM_WALLET_MNEMONIC_FILE", writeSecretFile(t, dir, "seed", "seed words of the test\n"))
	// Not secret-shaped: its _FILE spelling is not read.
	t.Setenv("TRON_NODE_ADDRESS_FILE", writeSecretFile(t, dir, "tron", "grpc.example.internal:50051"))

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with secrets in files: %v", err)
	}
	if cfg.Database.DSN != dsn || cfg.APIAuth.KeysJSON != keys ||
		cfg.Webhooks.SigningKey != strings.Repeat("A", 43) {
		t.Fatalf("settings from files: database %q, keys %q, webhook key %q", cfg.Database.DSN,
			cfg.APIAuth.KeysJSON, cfg.Webhooks.SigningKey)
	}
	if got := os.Getenv("ETHEREUM_WALLET_MNEMONIC"); got != "seed words of the test" {
		t.Fatalf("ETHEREUM_WALLET_MNEMONIC = %q, want the file's words for every later reader", got)
	}
	if _, set := os.LookupEnv("DATABASE_DSN_FILE"); set {
		t.Fatal("DATABASE_DSN_FILE is still set; a second load would read both spellings")
	}
	if got := os.Getenv("TRON_NODE_ADDRESS"); got != "" {
		t.Fatalf("TRON_NODE_ADDRESS = %q from a file, want only secret settings read from files", got)
	}
	if _, err := LoadConfig(); err != nil {
		t.Fatalf("a second load in the same process: %v", err)
	}
}

// Each refusal names the settings and the cause, never the file's path or its content.
func TestASecretFileThatCannotBeUsedIsNamedWithoutItsPathOrValue(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hunter2-dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unreadable := writeSecretFile(t, dir, "unreadable", "hunter2")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	// A FIFO left startup neither serving nor exiting; a device or a huge file read without end.
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value, file, want string
	}{
		{name: "both set", value: "hunter2", file: writeSecretFile(t, dir, "password", "hunter2"),
			want: "WEBHOOK_SIGNING_KEY and WEBHOOK_SIGNING_KEY_FILE are both set"},
		{name: "missing", file: filepath.Join(dir, "absent"),
			want: "WEBHOOK_SIGNING_KEY_FILE names a file fiatless cannot read (no such file or directory)"},
		{name: "a directory", file: dir, want: "WEBHOOK_SIGNING_KEY_FILE names a directory: mount the file that holds " +
			"WEBHOOK_SIGNING_KEY's value (a regular file of at most 64 KiB) at that path"},
		{name: "a named pipe", file: fifo, want: "WEBHOOK_SIGNING_KEY_FILE names a named pipe: mount the file"},
		{name: "a device", file: os.DevNull, want: "WEBHOOK_SIGNING_KEY_FILE names a device: mount the file"},
		{name: "larger than 64 KiB", file: writeSecretFile(t, dir, "large", strings.Repeat("A", 64<<10+1)),
			want: "WEBHOOK_SIGNING_KEY_FILE names a file larger than 64 KiB: mount the file"},
		{name: "unreadable", file: unreadable,
			want: "WEBHOOK_SIGNING_KEY_FILE names a file fiatless cannot read (permission denied)"},
		{name: "empty", file: writeSecretFile(t, dir, "empty", "\n\n"),
			want: "WEBHOOK_SIGNING_KEY_FILE names an empty file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			t.Setenv("WEBHOOK_SIGNING_KEY", tc.value)
			t.Setenv("WEBHOOK_SIGNING_KEY_FILE", tc.file)
			loaded := make(chan error, 1)
			go func() {
				_, err := LoadConfig()
				loaded <- err
			}()
			var err error
			select {
			case err = <-loaded:
			case <-time.After(10 * time.Second):
				t.Fatal("startup never returned: it waits on the file")
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hunter2") ||
				strings.Contains(err.Error(), "instead") {
				t.Fatalf("%v, want %q without the path, the value or another way to set it", err, tc.want)
			}
		})
	}
	// The composition's migrate job takes its URL from the file alone: the refusal offers no setting it would ignore.
	t.Run("the migrate job's database url", func(t *testing.T) {
		t.Setenv("FIATLESS_MIGRATION_DATABASE_URL_FILE", filepath.Join(dir, "database-url"))
		err := ReadSecretFiles()
		if err == nil || !strings.Contains(err.Error(), "FIATLESS_MIGRATION_DATABASE_URL_FILE names a file fiatless "+
			"cannot read (no such file or directory)") || strings.Contains(err.Error(), "instead") {
			t.Fatalf("%v, want the unreadable file named and no setting offered in its place", err)
		}
	})
	// Exactly 64 KiB is a file it reads (both registered for restore: the load sets one and unsets the other).
	t.Setenv("WEBHOOK_SIGNING_KEY", "")
	t.Setenv("WEBHOOK_SIGNING_KEY_FILE", writeSecretFile(t, dir, "largest", strings.Repeat("A", 64<<10)))
	if _, err := LoadConfig(); err != nil && strings.Contains(err.Error(), "WEBHOOK_SIGNING_KEY_FILE") {
		t.Fatalf("a 64 KiB secret file: %v", err)
	}
}
