package tron

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
)

const tronscanNamed = `the Tronscan request to TRONSCAN_BASE_URL (host "127.0.0.1") failed; check that setting and TRONSCAN_API_KEY`

// The status is a structured fact: what the request carried (the base URL's path, query or key) never reaches it.
func TestTronscanStatusIsNamedWithoutTheBaseURL(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer index.Close()
	client := tronscan.NewClient(index.URL+"/path-secret?apikey=query-secret", "key-secret", 0, nil)
	discovery, err := NewTronscanDiscovery(client, tronscanNamed)
	if err != nil {
		t.Fatal(err)
	}
	_, err = discovery.BlocksForAddress(context.Background(), walletAddress, 0, 0, 50)
	safe := &historybackfill.SafeError{}
	if !errors.As(err, &safe) || safe.Code != "history_tron_tronscan_misconfigured" || safe.BackPressure ||
		!safe.Retryable || !strings.HasPrefix(safe.Diagnostic, tronscanNamed+"; Tronscan answered HTTP 404 for /api/transaction") {
		t.Fatalf("got %v (diagnostic %q), want an attempt-spending misconfiguration naming HTTP 404", err, safe.Diagnostic)
	}
	for _, secret := range []string{"key-secret", "path-secret", "query-secret"} {
		if strings.Contains(safe.Diagnostic, secret) {
			t.Fatalf("the diagnostic quotes %s: %q", secret, safe.Diagnostic)
		}
	}
}
