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

// total, rangeTotal and the block number differ, so reading the wrong field fails.
func TestLatestBlockReadsTheNewestIndexedBlock(t *testing.T) {
	var path, sort, limit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, sort, limit = r.URL.Path, r.URL.Query().Get("sort"), r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"total":10000,"rangeTotal":71248950,"data":[{"number":71248949,"confirmed":false}]}`))
	}))
	defer server.Close()
	tip, err := NewClient(server.URL, "", 0, nil).LatestBlock(context.Background())
	if err != nil || tip != 71248949 {
		t.Fatalf("tip = %d (err %v), want 71248949", tip, err)
	}
	if path != "/api/block" || sort != "-number" || limit != "1" {
		t.Fatalf("asked %s sort=%q limit=%q, want the newest block from /api/block", path, sort, limit)
	}
}

// An error page names no block, so it must not read as block 0 or any other tip.
// Only a row naming the number asked answers it: a missing number would read as block 0.
func TestBlockByNumberListsOnlyTheBlockAsked(t *testing.T) {
	for body, listed := range map[string]bool{
		`{"data":[{"number":0,"hash":"00ab"}]}`:    true,
		`{"data":[{"hash":"00ab"}]}`:               false,
		`{"data":[{"number":1000,"hash":"00ab"}]}`: false,
		`{"data":[]}`: false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/block" || r.URL.RawQuery != "number=0" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		block, found, err := NewClient(server.URL, "", 0, nil).BlockByNumber(context.Background(), 0)
		server.Close()
		if err != nil || found != listed || (listed && block.Hash != "00ab") {
			t.Fatalf("%s: block %+v listed %v err %v, want listed %v", body, block, found, err, listed)
		}
	}
}

func TestLatestBlockRefusesAnAnswerWithNoBlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"total":0,"data":[]}`))
	}))
	defer server.Close()
	if tip, err := NewClient(server.URL, "", 0, nil).LatestBlock(context.Background()); err == nil {
		t.Fatalf("an answer with no block produced tip %d, want an error", tip)
	}
}

// An empty token_transfers beside a filled data is not an empty page.
func TestListTRC20FallsBackToDataField(t *testing.T) {
	for _, body := range []string{
		`{"total":1,"data":[{"transaction_id":"tx2","quant":"5"}]}`,
		`{"total":1,"token_transfers":[],"data":[{"transaction_id":"tx2","quant":"5"}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		page, err := NewClient(server.URL, "", 0, nil).ListTRC20Transfers(context.Background(), "Tw", "Tc", 0, 0, 0, 50)
		server.Close()
		if err != nil {
			t.Fatalf("%s: list: %v", body, err)
		}
		if len(page.Transfers) != 1 || page.Transfers[0].TransactionID != "tx2" {
			t.Fatalf("%s: data-field fallback failed: %+v", body, page.Transfers)
		}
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

// An error answered with HTTP 200 has no list and no count; read as an empty page, it would end a walk.
func TestAPageWithoutItsListOrItsTotalIsRefused(t *testing.T) {
	for _, lister := range []struct {
		name  string
		lists []string
		call  func(*Client) error
	}{
		{"transactions", []string{"data"}, func(c *Client) error {
			_, err := c.ListTransactions(context.Background(), "TTest", 0, 0, 0, 10)
			return err
		}},
		{"trc20", []string{"token_transfers", "data"}, func(c *Client) error {
			_, err := c.ListTRC20Transfers(context.Background(), "TTest", "TContract", 0, 0, 0, 10)
			return err
		}},
		{"trx", []string{"data"}, func(c *Client) error {
			_, err := c.ListTRXTransfers(context.Background(), "TTest", 0, 0, 0, 10)
			return err
		}},
	} {
		bodies := map[string]bool{
			`{}`:                                 true,
			`{"Error":"request rate exceeded"}`:  true,
			`{"total":10000}`:                    true,
			`{"total":10000,"rangeTotal":10000}`: true,
		}
		for _, list := range lister.lists {
			bodies[`{"total":3,"`+list+`":null}`] = true
			bodies[`{"`+list+`":[]}`] = true
			bodies[`{"total":null,"`+list+`":[]}`] = true
			bodies[`{"rangeTotal":10000,"`+list+`":[]}`] = true
			// An empty page is a page, and a count is not held to Tronscan's 10000 sentinel.
			bodies[`{"total":0,"`+list+`":[]}`] = false
			bodies[`{"total":7,"`+list+`":[]}`] = false
			bodies[`{"total":10000,"`+list+`":[]}`] = false
		}
		for body, refused := range bodies {
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
			err := lister.call(NewClient(server.URL, "", 0, nil))
			server.Close()
			if refused && !errors.Is(err, ErrNotAPage) || !refused && err != nil {
				t.Errorf("%s: %s read with error %v, want refused=%v", lister.name, body, err, refused)
			}
		}
	}
}

// The live payload shapes (true on TRC-20, 1 on TRX); true/false on both would pass against the defect.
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

	var trx TRXTransfer
	if err := json.Unmarshal([]byte(`{"confirmed":"maybe"}`), &trx); err == nil {
		t.Fatal("an unreadable boolean was accepted; it must be refused, not defaulted")
	}
}

// The defect only shows when total sits at the 10000 cap while rangeTotal exceeds it.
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
