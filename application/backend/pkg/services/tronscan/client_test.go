package tronscan

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListTRC20SendsWindowParams(t *testing.T) {
	var gotQuery, gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotKey = r.Header.Get(apiKeyHeader)
		_, _ = w.Write([]byte(`{"total":1,"token_transfers":[{"transaction_id":"tx1","block":5,"block_ts":1700000000000,"from_address":"Tfrom","to_address":"Tto","quant":"1000000","contract_address":"Tc","confirmed":true,"contractRet":"SUCCESS","tokenInfo":{"tokenDecimal":6}}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "secret-key", 0, nil)
	page, err := client.ListTRC20Transfers(context.Background(), "Tw", "Tc", 1000, 2000, 0, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page.Total != 1 || len(page.Transfers) != 1 {
		t.Fatalf("unexpected page %+v", page)
	}
	if page.Transfers[0].TransactionID != "tx1" || page.Transfers[0].Quant != "1000000" {
		t.Fatalf("unexpected transfer %+v", page.Transfers[0])
	}
	if gotKey != "secret-key" {
		t.Fatalf("api key header = %q, want secret-key", gotKey)
	}
	for _, want := range []string{"relatedAddress=Tw", "contract_address=Tc", "start_timestamp=1000", "end_timestamp=2000", "sort=-timestamp"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
}

func TestListTRC20FallsBackToDataField(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"total":1,"data":[{"transaction_id":"tx2","quant":"5"}]}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, "", 0, nil)
	page, err := client.ListTRC20Transfers(context.Background(), "Tw", "Tc", 0, 0, 0, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Transfers) != 1 || page.Transfers[0].TransactionID != "tx2" {
		t.Fatalf("data-field fallback failed: %+v", page.Transfers)
	}
}

func TestListTRXDecodesLegacyFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Legacy spellings: timestamp, transferFromAddress/transferToAddress.
		_, _ = w.Write([]byte(`{"total":1,"data":[{"hash":"h1","block":9,"timestamp":1700000000123,"transferFromAddress":"Tf","transferToAddress":"Tt","amount":"1500000","confirmed":true,"contract_ret":"SUCCESS"}]}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, "", 0, nil)
	page, err := client.ListTRXTransfers(context.Background(), "Tw", 0, 0, 0, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Transfers) != 1 {
		t.Fatalf("want 1 transfer, got %d", len(page.Transfers))
	}
	tr := page.Transfers[0]
	if tr.Sender() != "Tf" || tr.Recipient() != "Tt" || tr.TimestampMS() != 1700000000123 {
		t.Fatalf("legacy field decode failed: %+v", tr)
	}
}

func TestRateLimitErrorIsTyped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	client := NewClient(server.URL, "secret-key", 0, nil)
	_, err := client.ListTRXTransfers(context.Background(), "Tw", 0, 0, 0, 50)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("error leaks api key: %q", err)
	}
}

// TestBothListersAskForTheirTotal.
//
// History proves a Tronscan walk covered its range by holding the endpoint to
// its own reported total, and Tronscan omits `total` unless `count=true` is
// sent. The TRC-20 lister always sent it; the TRX one did not, so every native
// walk would have reported total 0 and been refused as unproven — history dead
// for TRX, with a message blaming the provider.
func TestBothListersAskForTheirTotal(t *testing.T) {
	for _, probe := range []struct {
		name string
		call func(*Client) error
	}{
		{"trx", func(c *Client) error {
			_, err := c.ListTRXTransfers(context.Background(), "TTest", 0, 0, 0, 10)
			return err
		}},
		{"trc20", func(c *Client) error {
			_, err := c.ListTRC20Transfers(context.Background(), "TTest", "TContract", 0, 0, 0, 10)
			return err
		}},
	} {
		t.Run(probe.name, func(t *testing.T) {
			var asked string
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					asked = r.URL.Query().Get("count")
					_, _ = w.Write([]byte(`{"total":0,"data":[]}`))
				}))
			defer server.Close()

			client := NewClient(server.URL, "", 0, nil)
			if err := probe.call(client); err != nil {
				t.Fatalf("list: %v", err)
			}
			if asked != "true" {
				t.Fatalf("count=%q, want true; without it Tronscan omits the total the "+
					"coverage proof reads", asked)
			}
		})
	}
}
