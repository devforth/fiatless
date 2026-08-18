package tronscan

import (
	"context"
	"encoding/json"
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

// TestBothEndpointSpellingsOfConfirmedDecode pins a defect that made every Tron
// wallet on Nile permanently unsweepable.
//
// One Tronscan deployment answers /api/token_trc20/transfers with
// "confirmed": true and /api/transfer/trx with "confirmed": 1, for identically
// named fields. Both structs declared plain bool, so every TRX-phase page
// failed to decode. That error is not a provider call failure, so the history
// classifier's fallback arm made it PERMANENT and non-retryable -- and seven
// sweep sites require history_sync_status='completed'.
//
// The payloads below are the shapes observed live on nileapi.tronscan.org on
// 2026-08-18, not invented ones: the int spelling on the TRX endpoint is the
// whole point, and a fixture using true/false on both would pass against the
// defect.
func TestBothEndpointSpellingsOfConfirmedDecode(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"trx endpoint spells it as an integer", `{"confirmed":1,"revert":0}`, true},
		{"trc20 endpoint spells it as a boolean", `{"confirmed":true,"revert":false}`, true},
		{"integer zero is false", `{"confirmed":0,"revert":1}`, false},
		{"absent field stays false", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trx TRXTransfer
			if err := json.Unmarshal([]byte(tc.body), &trx); err != nil {
				t.Fatalf("TRXTransfer: %v", err)
			}
			if bool(trx.Confirmed) != tc.want {
				t.Fatalf("TRXTransfer.Confirmed = %v, want %v", bool(trx.Confirmed), tc.want)
			}
			var trc20 TRC20Transfer
			if err := json.Unmarshal([]byte(tc.body), &trc20); err != nil {
				t.Fatalf("TRC20Transfer: %v", err)
			}
			if bool(trc20.Confirmed) != tc.want {
				t.Fatalf("TRC20Transfer.Confirmed = %v, want %v", bool(trc20.Confirmed), tc.want)
			}
		})
	}

	// A value that is neither spelling must still be refused rather than
	// silently read as false.
	var trx TRXTransfer
	if err := json.Unmarshal([]byte(`{"confirmed":"maybe"}`), &trx); err == nil {
		t.Fatal("an unreadable boolean was accepted; it must be refused, not defaulted")
	}
}

// TestTheUncappedRowCountWins pins a false-completeness defect on the money path.
//
// Tronscan caps `total` at 10000 and reports the real figure in `rangeTotal`.
// Measured against apilist.tronscanapi.com on 2026-08-18: three busy mainnet
// addresses all returned total=10000 while rangeTotal read 237,965 / 930,188 /
// 2,688,980. verifyWalkCoverage compares consumed rows against this number and
// treats agreement as proof the address was read to its beginning, so believing
// `total` lets a walk stop at 10000 rows and mark a 230,000-row history
// 'completed' -- the exact status seven sweep sites read before spending.
//
// The numbers below are the observed pair, not round ones: the defect is
// invisible unless total sits at the cap while rangeTotal exceeds it.
func TestTheUncappedRowCountWins(t *testing.T) {
	body := `{"total":10000,"rangeTotal":237965,"data":[],"token_transfers":[]}`
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer server.Close()
	client := NewClient(server.URL, "", 0, nil)

	trx, err := client.ListTRXTransfers(context.Background(), "TTest", 0, 0, 0, 10)
	if err != nil {
		t.Fatalf("ListTRXTransfers: %v", err)
	}
	if trx.Total != 237965 {
		t.Fatalf("TRX total = %d, want the uncapped 237965; a capped 10000 marks an "+
			"incomplete history complete", trx.Total)
	}

	trc20, err := client.ListTRC20Transfers(context.Background(), "TTest", "TContract", 0, 0, 0, 10)
	if err != nil {
		t.Fatalf("ListTRC20Transfers: %v", err)
	}
	if trc20.Total != 237965 {
		t.Fatalf("TRC-20 total = %d, want the uncapped 237965", trc20.Total)
	}

	// When Tronscan reports no rangeTotal at all, total stands -- small
	// addresses report the two identically and must not regress.
	plain := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"total":24,"data":[]}`)) }))
	defer plain.Close()
	small, err := NewClient(plain.URL, "", 0, nil).ListTRXTransfers(context.Background(), "TTest", 0, 0, 0, 10)
	if err != nil {
		t.Fatalf("small ListTRXTransfers: %v", err)
	}
	if small.Total != 24 {
		t.Fatalf("small total = %d, want 24", small.Total)
	}
}
