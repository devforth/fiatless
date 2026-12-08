package testutil

import (
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Terminates TLS in front of the plaintext PostgreSQL at upstream, so sslmode=verify-full reaches it at address;
// caFile holds the certificate that trusts the relay, which names 127.0.0.1.
func PostgresTLSRelay(t *testing.T, upstream string) (address, caFile string) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := server.TLS.Certificates[0]
	root := server.Certificate()
	server.Close()
	caFile = filepath.Join(t.TempDir(), "database-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}), 0o600); err != nil {
		t.Fatalf("write the database TLS relay's CA: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the database TLS relay: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go relayPostgresTLS(client, upstream, certificate)
		}
	}()
	return listener.Addr().String(), caFile
}

// PostgresRoleDSN as the api's admission takes it: sslmode=verify-full through PostgresTLSRelay, its CA named.
func PostgresVerifiedRoleDSN(t *testing.T, db *gorm.DB, role string) string {
	t.Helper()
	return PostgresVerifiedDSN(t, PostgresRoleDSN(t, db, role))
}

// A plaintext connection string as the api's admission takes it, through PostgresTLSRelay.
func PostgresVerifiedDSN(t *testing.T, dsn string) string {
	t.Helper()
	plain, err := pgconn.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse the test database DSN: %v", err)
	}
	address, caFile := PostgresTLSRelay(t, net.JoinHostPort(plain.Host, strconv.Itoa(int(plain.Port))))
	host, port, _ := net.SplitHostPort(address)
	return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=verify-full sslrootcert=%s TimeZone=UTC",
		host, port, dsnValue(plain.User), dsnValue(plain.Password), dsnValue(plain.Database), dsnValue(caFile))
}

// Answers the client's SSLRequest, then relays the decrypted stream to the plaintext database.
func relayPostgresTLS(client net.Conn, upstream string, certificate tls.Certificate) {
	defer client.Close()
	if _, err := io.ReadFull(client, make([]byte, 8)); err != nil {
		return
	}
	if _, err := client.Write([]byte{'S'}); err != nil {
		return
	}
	secure := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{certificate}})
	database, err := net.Dial("tcp", upstream)
	if err != nil {
		return
	}
	defer database.Close()
	go func() {
		_, _ = io.Copy(database, secure)
		_ = database.Close()
	}()
	_, _ = io.Copy(secure, database)
}
