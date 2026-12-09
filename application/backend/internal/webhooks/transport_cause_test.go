package webhooks_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

// A delivery its endpoint's expired certificate refuses reads endpoint_unreachable; the log names the certificate,
// never the endpoint's URL.
func TestAnUnreachableDeliveryLogsItsTransportCause(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	authority, endpoint := expiredCertificate(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{endpoint}}
	// The refused handshake's log line comes from the server's goroutine: kept off the default logger the test reads.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}

	const secret = "merchant-credential-in-the-path"
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (?, ?)`,
		uuid.New(), server.URL+"/hooks/"+secret)
	emitEvents(t, db, 1)
	store, err := webhooks.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := webhooks.NewWorker(store, signer, client, webhooks.WorkerConfig{
		LeaseDuration: time.Minute, RequestTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("process: %v", err)
	}

	if failed := scalar(t, db, `SELECT count(*) FROM webhook_deliveries
		WHERE status = 'pending' AND last_error_code = 'endpoint_unreachable'`); failed != 1 {
		t.Fatalf("%d deliveries read endpoint_unreachable, want 1", failed)
	}
	logged := logs.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "endpoint_unreachable") ||
		!strings.Contains(logged, "certificate has expired") {
		t.Fatalf("the log does not name the expired certificate:\n%s", logged)
	}
	if strings.Contains(logged, secret) {
		t.Fatalf("the log carries the endpoint's URL:\n%s", logged)
	}
}

// A CA the client trusts, and an endpoint certificate it signed that expired yesterday.
func expiredCertificate(t *testing.T) (*x509.Certificate, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "cause-test CA"},
		NotBefore: now.Add(-72 * time.Hour), NotAfter: now.Add(72 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:   now.Add(-48 * time.Hour), NotAfter: now.Add(-24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, authority, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return authority, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}
