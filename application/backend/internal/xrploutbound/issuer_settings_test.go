package xrploutbound

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const lsfDefaultRipple = 0x00800000

// Global Freeze and a transfer fee live on the issuer's AccountRoot, not on any line. Under either no payment between
// holders delivers, so none of the currency is payable and its payout fails by name before signing. Through the real
// node client, as the runtime role.
func TestAnIssuerSettingThatStopsHolderPaymentsFailsThePayoutBeforeSigning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want, simulated string
		flags, transferRate   uint32
	}{
		{"global freeze", RefusalGlobalFreeze, "tecPATH_DRY", lsfDefaultRipple | lsfGlobalFreeze, 0},
		{"transfer fee 0.2%", RefusalTransferFee, "tecPATH_PARTIAL", lsfDefaultRipple, 1_002_000_000},
		{"a rate of exactly one is no fee", "", "tesSUCCESS", lsfDefaultRipple, 1_000_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			f.treasuryWallet(t)
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '10 years' WHERE id = ?`,
				f.fixture.withdrawalID)
			fake, node := startPagedRippled(t)
			fake.issuerFlags, fake.transferRate, fake.simulateResult = tc.flags, tc.transferRate, tc.simulated
			// The line as a replica that never read the issuer recorded it.
			f.trustLineAt(t, treasuryAddress, exactIssuedAmount, 900)

			if err := f.readTreasuryAs(t, "observer", node); err != nil {
				t.Fatalf("observer: %v", err)
			}
			payableBefore := f.payableOf(t, f.issuedAssetID)
			lastErr := f.runLane(t, node, 2)

			if tc.want == "" {
				if payableBefore != exactIssuedAmount || fake.sent() != 1 {
					t.Fatalf("USD payable %s and %d submit(s) (last cycle answered %v), want the whole line "+
						"payable and the payout sent", payableBefore, fake.sent(), lastErr)
				}
				return
			}
			if got := f.failedAtOnce(t); got != "failed/"+tc.want+"/false/1/0/0/withdrawal.failed" {
				t.Fatalf("status/failure/retryable/attempts/holds/intents/events = %s (last cycle answered %v), "+
					"want failed by name on its first attempt, nothing held or signed", got, lastErr)
			}
			payableAfter := f.payableOf(t, f.issuedAssetID)
			if payableBefore != "0" || payableAfter != "0" || fake.sent() != 0 {
				t.Fatalf("USD payable %s before and %s after, %d submit(s); want 0, 0 and none",
					payableBefore, payableAfter, fake.sent())
			}

			// Lifted, the next reading pays again.
			fake.mu.Lock()
			fake.issuerFlags, fake.transferRate = lsfDefaultRipple, 0
			fake.mu.Unlock()
			mustExec(t, f.db, `UPDATE xrpl_account_reserves SET observed_at = observed_at - interval '11 minutes'`)
			if err := f.readTreasuryAs(t, "observer", node); err != nil {
				t.Fatalf("observer once the issuer lifted it: %v", err)
			}
			if got := f.payableOf(t, f.issuedAssetID); got != exactIssuedAmount {
				t.Fatalf("USD payable %s once the issuer lifted its %s, want the whole line", got, tc.name)
			}
		})
	}
}

// An issuer answer that names no account would read as no freeze and no fee.
func TestAnIssuerAnswerWithoutAValidatedAccountIsNoReading(t *testing.T) {
	t.Parallel()
	for name, info := range map[string]string{
		"no account data": `{"result":{"account_data":{},"ledger_index":950,"validated":true,"status":"success"}}`,
		"not validated": `{"result":{"account_data":{"Sequence":7,"Flags":0},"ledger_index":950,` +
			`"validated":false,"status":"success"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				body, _ := io.ReadAll(request.Body)
				if strings.Contains(string(body), `"account_lines"`) {
					_, _ = fmt.Fprintf(w, `{"result":{"lines":[{"account":%q,"currency":"USD","balance":"5",`+
						`"limit":"10"}],"ledger_index":950,"validated":true,"status":"success"}}`, issuerAddress)
					return
				}
				_, _ = io.WriteString(w, info)
			}))
			t.Cleanup(server.Close)
			node, err := NewNodeRPC(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}

			line, err := node.TrustLine(context.Background(), treasuryAddress, "USD", issuerAddress)

			if err == nil || !strings.Contains(err.Error(), "answered no validated account for the issuer") {
				t.Fatalf("line %+v, error %v; want the issuer's answer refused", line, err)
			}
		})
	}
}

// status/failure/retryable/attempts/holds/intents/terminal events of the issued payout
func (f *issuedFixture) failedAtOnce(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || COALESCE(failure_code, '-') || '/' || COALESCE(failure_retryable::text, '-') || '/' ||
		       attempt_count || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       COALESCE((SELECT string_agg(event_type, ',') FROM outbox_events
		                  WHERE aggregate_id = w.id::text
		                    AND event_type IN ('withdrawal.confirmed', 'withdrawal.failed',
		                                       'withdrawal.attempts_exhausted')), '-')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
}
