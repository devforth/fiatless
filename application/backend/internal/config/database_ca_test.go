package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each refusal names the setting at fault, never the password.
func TestAnUnusableDatabaseCAIsNamedWithoutThePassword(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, rootCert, want string }{
		{"missing", filepath.Join(dir, "absent.pem"),
			"DATABASE_DSN names a TLS file (sslrootcert, sslcert or sslkey) the api cannot read (no such file or directory)"},
		{"a directory", dir,
			"DATABASE_DSN names a TLS file (sslrootcert, sslcert or sslkey) the api cannot read (is a directory)"},
		{"not PEM", notPEM, "DATABASE_DSN's sslrootcert names a file that holds no PEM certificate"},
	} {
		err := (DatabaseConfig{DSN: "postgres://fiatless_runtime:hunter2@db/fiatless?sslmode=verify-full&sslrootcert=" +
			url.QueryEscape(tc.rootCert)}).Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v, want %q without the password", tc.name, err, tc.want)
		}
	}
}
