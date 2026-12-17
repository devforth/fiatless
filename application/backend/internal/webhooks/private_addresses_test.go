package webhooks_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
	"github.com/devforth/fiatless/application/backend/internal/webhooks/destination"
)

// Answers loopback for every name, as a rebinding DNS server does once the endpoint is registered.
type rebindingResolver struct{ lookups atomic.Int64 }

func (r *rebindingResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.lookups.Add(1)
	return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
}

// Registration takes a name unresolved: each dial judges the address it resolves to, allowed only while its range is.
func TestANameThatRebindsToAPrivateAddressIsRefusedAtTheDial(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	var reached, connected atomic.Int64
	merchant := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	// A refused address is never connected to, not only sent nothing.
	merchant.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connected.Add(1)
		}
	}
	merchant.Start()
	t.Cleanup(merchant.Close)
	_, port, err := net.SplitHostPort(merchant.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	external, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := external.RegisterWebhookEndpoint(ctx, repositories.RegisterWebhookEndpointParams{
		URL: "http://merchant.rebind.test:" + port + "/hook", RegisteredBy: "rebind-test",
	}); err != nil || !created {
		t.Fatalf("register the name while blocked: created %t, %v", created, err)
	}

	resolver := &rebindingResolver{}
	dialer := destination.NewDialer()
	transport := httpclient.NewRestrictedTransportWithOptions(httpclient.RestrictedTransportOptions{
		AllowPrivate: true, Resolver: resolver, DialContext: dialer.DialContext,
	})
	store, err := webhooks.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := webhooks.NewWorker(store, signer, &http.Client{Transport: transport},
		webhooks.WorkerConfig{LeaseDuration: time.Minute, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	pass := func() {
		t.Helper()
		if err := dialer.Refresh(ctx, db); err != nil {
			t.Fatalf("read the setting: %v", err)
		}
		testutil.MustExec(t, db, `UPDATE webhook_deliveries SET next_attempt_at = clock_timestamp() WHERE status = 'pending'`)
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("a delivery pass: %v", err)
		}
	}
	refused := func() int64 {
		return scalar(t, db, `SELECT count(*) FROM webhook_deliveries
			WHERE status = 'pending' AND last_error_code = 'endpoint_unreachable'`)
	}

	emitEvents(t, db, 1)
	pass()
	if reached.Load() != 0 || connected.Load() != 0 || resolver.lookups.Load() == 0 || refused() != 1 {
		t.Fatalf("blocked, the name that resolves to loopback was connected to %d times and reached %d times after "+
			"%d lookups, %d deliveries refused; want none and the one refused", connected.Load(), reached.Load(),
			resolver.lookups.Load(), refused())
	}

	// The operator opens loopback: the same delivery goes through, on a connection the pool keeps.
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	pass()
	if reached.Load() != 1 || connected.Load() != 1 ||
		scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`) != 1 {
		t.Fatalf("allowed, the merchant was connected to %d times and reached %d times; want the refused delivery "+
			"sent once on one connection", connected.Load(), reached.Load())
	}

	// Blocked again: the connection the allowed delivery left open carries nothing more, and no new one is made.
	testutil.MustExec(t, db, `UPDATE webhook_private_addresses SET block_private_addresses = true`)
	emitEvents(t, db, 1)
	pass()
	if reached.Load() != 1 || connected.Load() != 1 || refused() != 1 {
		t.Fatalf("blocked again, the merchant was connected to %d times and reached %d times, %d deliveries "+
			"refused; want 1, 1 and 1", connected.Load(), reached.Load(), refused())
	}
}
