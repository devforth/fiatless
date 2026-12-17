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

// The api and the console read a _FILE twin for every name the release contract treats as a secret or an endpoint.
func TestEverySecretShapeTheContractKnowsCanComeFromAFile(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	contract := read("scripts/release/verify-production-contract.sh")
	var shapes []string
	for _, name := range []string{"SECRET_KEY_RE", "URL_KEY_RE"} {
		found := regexp.MustCompile(`(?m)^` + name + `='\(([A-Z_|]+)\)\$'$`).FindStringSubmatch(contract)
		if found == nil {
			t.Fatalf("verify-production-contract.sh no longer defines %s as this test reads it", name)
		}
		shapes = append(shapes, strings.Split(found[1], "|")...)
	}
	for _, shape := range shapes {
		if !slices.ContainsFunc(secretFileSuffixes, func(suffix string) bool { return strings.HasSuffix(shape, suffix) }) {
			t.Errorf("the contract treats a name ending in %s as a secret or an endpoint; the api reads no _FILE for it", shape)
		}
	}
	block := regexp.MustCompile(`(?s)const SECRET_SUFFIXES = \[(.*?)\];`).
		FindStringSubmatch(read("application/frontend/admin-app/src/secretFiles.ts"))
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
	keys := `[{"id":"test","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["ledger:read"]}]`
	// Registered for restore: LoadConfig sets each name and unsets its _FILE twin.
	for _, name := range []string{"DATABASE_PASSWORD", "API_AUTH_KEYS_JSON", "WEBHOOK_SIGNING_KEY",
		"ETHEREUM_WALLET_MNEMONIC", "TRON_NODE_ADDRESS", "DATABASE_DSN"} {
		t.Setenv(name, "")
	}
	t.Setenv("MODE", string(ModeMainnet))
	t.Setenv("DATABASE_HOST", "db.example.internal")
	t.Setenv("DATABASE_PASSWORD_FILE", writeSecretFile(t, dir, "database-password", "pass word\n"))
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
	if cfg.Database.Password != "pass word" || cfg.APIAuth.KeysJSON != keys ||
		cfg.Webhooks.SigningKey != strings.Repeat("A", 43) {
		t.Fatalf("settings from files: password %q, keys %q, webhook key %q", cfg.Database.Password,
			cfg.APIAuth.KeysJSON, cfg.Webhooks.SigningKey)
	}
	if got := os.Getenv("ETHEREUM_WALLET_MNEMONIC"); got != "seed words of the test" {
		t.Fatalf("ETHEREUM_WALLET_MNEMONIC = %q, want the file's words for every later reader", got)
	}
	if _, set := os.LookupEnv("DATABASE_PASSWORD_FILE"); set {
		t.Fatal("DATABASE_PASSWORD_FILE is still set; a second load would read both spellings")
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
			want: "DATABASE_PASSWORD and DATABASE_PASSWORD_FILE are both set"},
		{name: "missing", file: filepath.Join(dir, "absent"),
			want: "DATABASE_PASSWORD_FILE names a file fiatless cannot read (no such file or directory)"},
		{name: "a directory", file: dir, want: "DATABASE_PASSWORD_FILE names a directory: mount the file that holds " +
			"DATABASE_PASSWORD's value (a regular file of at most 64 KiB) at that path"},
		{name: "a named pipe", file: fifo, want: "DATABASE_PASSWORD_FILE names a named pipe: mount the file"},
		{name: "a device", file: os.DevNull, want: "DATABASE_PASSWORD_FILE names a device: mount the file"},
		{name: "larger than 64 KiB", file: writeSecretFile(t, dir, "large", strings.Repeat("A", 64<<10+1)),
			want: "DATABASE_PASSWORD_FILE names a file larger than 64 KiB: mount the file"},
		{name: "unreadable", file: unreadable,
			want: "DATABASE_PASSWORD_FILE names a file fiatless cannot read (permission denied)"},
		{name: "empty", file: writeSecretFile(t, dir, "empty", "\n\n"),
			want: "DATABASE_PASSWORD_FILE names an empty file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			t.Setenv("DATABASE_PASSWORD", tc.value)
			t.Setenv("DATABASE_PASSWORD_FILE", tc.file)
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
	t.Setenv("DATABASE_PASSWORD", "")
	t.Setenv("DATABASE_PASSWORD_FILE", writeSecretFile(t, dir, "largest", strings.Repeat("A", 64<<10)))
	if _, err := LoadConfig(); err != nil && strings.Contains(err.Error(), "DATABASE_PASSWORD_FILE") {
		t.Fatalf("a 64 KiB secret file: %v", err)
	}
}
