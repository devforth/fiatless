package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// rippled answers actNotFound beside the ledger it looked in (lookupLedger fills it before the account is read): a
// validated one is where the account is absent. The current ledger, or an answer naming none, binds nothing.
func TestAnAccountNotFoundNamesTheValidatedLedgerItWasAbsentAt(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]uint32{
		`"ledger_hash":"` + strings.Repeat("AB", 32) + `","ledger_index":7531,"validated":true`: 7531,
		`"ledger_current_index":7532,"validated":false`:                                         0,
		`"ledger_index":7533,"validated":false`:                                                 0,
		`"validated":true`:                                                                      0,
		`"ledger_index":"7531","validated":true`:                                                0,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":{"account":"` + treasuryAddress + `","error":"actNotFound",` +
				`"error_code":19,"error_message":"Account not found.",` + answer + `,"status":"error"}}`))
		}))
		node, err := NewNodeRPC(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, err = node.AccountState(context.Background(), treasuryAddress)
		server.Close()
		if !errors.Is(err, ErrAccountNotFound) || AbsentAt(err) != want {
			t.Fatalf("actNotFound with %s = %v absent at %d, want absent at %d", answer, err, AbsentAt(err), want)
		}
	}
}

// TREASURY-LIVE-BALANCE (owner 11-24): a treasury the network has never funded reads 0 of every asset at once, at the
// validated ledger the node named, instead of not read; an answer that named no ledger records nothing. The payout lane
// reads the treasury itself where payouts run, so it records the same as the observer.
func TestATreasuryNeverFundedReadsZeroAtTheLedgerItWasAbsentAt(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"observer", "payout lane"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			f := newIssuedFixture(t, false)
			// Nothing due: the read is the treasury's own.
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour'`)
			absent := func(ledger uint32) *reserveNode {
				return &reserveNode{readErr: fmt.Errorf("%w: %w", ErrAccountNotFound,
					&commandError{method: "account_info", code: "actNotFound", absentAt: ledger})}
			}
			if err := f.readTreasuryAs(t, lane, absent(0)); err != nil {
				t.Fatalf("an absence at no named ledger: %v", err)
			}
			if xrp, usd := f.custodyOf(t, f.assetID), f.custodyOf(t, f.issuedAssetID); xrp != "none" || usd != "none" {
				t.Fatalf("an absence at no named ledger reads XRP %s and USD %s, want neither read", xrp, usd)
			}
			if err := f.readTreasuryAs(t, lane, absent(900)); err != nil {
				t.Fatalf("a treasury never funded: %v", err)
			}
			if xrp, usd := f.custodyOf(t, f.assetID), f.custodyOf(t, f.issuedAssetID); xrp != "900/0/node/true" ||
				usd != "900/0/node/true" {
				t.Fatalf("a treasury never funded reads XRP %s and USD %s, want 0 of each at ledger 900", xrp, usd)
			}
		})
	}
}
