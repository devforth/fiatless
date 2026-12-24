package db_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/db"
)

// A certificate for 127.0.0.1 alone, and the file that trusts it.
func loopbackCertificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, path
}

// A listener that answers PostgreSQL's SSLRequest as answer says.
func fakeDatabase(t *testing.T, answer func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				request := make([]byte, 8)
				if _, err := io.ReadFull(conn, request); err == nil {
					answer(conn)
				}
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

// A TLS failure names what is wrong with the connection, not the type of pgx's join of its attempts.
func TestAFailedTLSConnectNamesWhatIsWrong(t *testing.T) {
	certificate, caFile := loopbackCertificate(t)
	_, otherCA := loopbackCertificate(t)
	speaksTLS := fakeDatabase(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("S"))
		// The first read finishes the handshake and takes the startup message; then the server hangs up.
		_, _ = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}}).Read(make([]byte, 1024))
	})
	refusesTLS := fakeDatabase(t, func(conn net.Conn) { _, _ = conn.Write([]byte("N")) })
	https := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(https.Close)
	_, httpsPort, _ := net.SplitHostPort(strings.TrimPrefix(https.URL, "https://"))
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(plain.Close)
	_, plainPort, _ := net.SplitHostPort(strings.TrimPrefix(plain.URL, "http://"))
	dsn := func(host, port, mode, rootCert string) string {
		return fmt.Sprintf("host=%s port=%s user=fiatless password=zz26pasted dbname=fiatless sslmode=%s "+
			"sslrootcert=%s", host, port, mode, rootCert)
	}
	t.Cleanup(db.SetConnectAttemptTimeout(time.Second))
	for _, test := range []struct {
		name, dsn, want string
		final           bool
	}{
		{"a certificate an unknown CA signed", dsn("127.0.0.1", speaksTLS, "verify-full", otherCA),
			"name its CA bundle as sslrootcert= in DATABASE_DSN", true},
		{"a certificate the CA sslrootcert names signed", dsn("127.0.0.1", speaksTLS, "verify-full", caFile),
			"ended PostgreSQL's handshake", false},
		{"a host name the certificate does not carry", dsn("localhost", speaksTLS, "verify-full", caFile),
			"DATABASE_DSN's host is not a name the database's certificate carries", true},
		{"a server that offers no TLS", dsn("127.0.0.1", refusesTLS, "verify-full", caFile),
			"the server at DATABASE_DSN's host and port offers no TLS", false},
		{"a TLS port that is not PostgreSQL", dsn("127.0.0.1", httpsPort, "verify-full", caFile),
			"ended PostgreSQL's handshake: correct the port if it is not PostgreSQL", false},
		{"a port that takes the connection and never answers", dsn("127.0.0.1", plainPort, "disable", caFile),
			"did not answer PostgreSQL's handshake inside 1s", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			handle, err := db.OpenAndPing(ctx, test.dsn)
			if err == nil {
				if sqlDB, err := handle.DB(); err == nil {
					_ = sqlDB.Close()
				}
				t.Fatal("the connect succeeded")
			}
			reason, final := db.ConnectFailure(err, "DATABASE_DSN")
			if !strings.Contains(reason, test.want) || strings.Contains(reason, "zz26") || final != test.final {
				t.Errorf("the failure reads %q (final %t), want %q (final %t) and nothing of the value (driver: %v)",
					reason, final, test.want, test.final, err)
			}
		})
	}
}

// The fallback names the first attempt's own error, not pgx's join of them all.
func TestAnUnknownConnectFailureNamesItsFirstAttemptsType(t *testing.T) {
	reason, final := db.ConnectFailure(fmt.Errorf("ping postgres: %w",
		errors.Join(fmt.Errorf("127.0.0.1:5432: %w", &net.AddrError{Err: "zz26", Addr: "zz26"}),
			errors.New("second"))), "DATABASE_DSN")
	if final || !strings.Contains(reason, "(*net.AddrError)") || strings.Contains(reason, "zz26") {
		t.Fatalf("the failure reads %q (final %t), want the first attempt's type", reason, final)
	}
}
