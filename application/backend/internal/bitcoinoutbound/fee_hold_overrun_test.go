package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A payout sent and mined whose transaction paid feeSat over a hold of heldSat. The lane holds the dearest version it
// signs, so its own rows are rewritten.
func (f *outboundFixture) landCharging(t *testing.T, feeSat, heldSat int64) {
	t.Helper()
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outpoints := f.spentOutpoints(t, prepared.CoinReservationID)
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, prepared.TxID, nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	testutil.WithTriggersDisabled(t, f.db, "bitcoin_transaction_intents", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE bitcoin_transaction_intents
			SET fee_sat = ?, change_sat = change_sat + fee_sat - ? WHERE txid = ?`, feeSat, feeSat, prepared.TxID)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawal_reservations SET amount = ?::numeric / 100000000
			WHERE withdrawal_id = ? AND purpose = 'network_fee'`, heldSat, f.withdrawalID)
	})
	f.observeSpend(t, prepared.TxID, outpoints)
}

func (f *outboundFixture) feeSettlement(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || ' postings=' || COALESCE((SELECT string_agg(role || ':' || trim_scale(amount)::text, ','
		                                                               ORDER BY role)
		                                               FROM ledger_postings WHERE withdrawal_id = w.id), '-') ||
		       ' incidents=' || COALESCE((SELECT string_agg(incident.kind || ':' || trim_scale(incident.amount)::text ||
		                                                    ' at ' || payer.address, ',')
		                                    FROM treasury_incidents AS incident
		                                    JOIN wallets AS payer ON payer.id = incident.wallet_id), '-')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}

// A Bitcoin transaction names no sender: its fee past the hold is named at the network's treasury, as the lane's role.
func TestABitcoinPayoutChargedPastItsFeeHoldSettlesAndNamesTheOverrun(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		feeSat, heldSat int64
		fee, incidents  string
	}{
		{"past the hold", 1_200, 1_000, "0.000012", "fee_hold_overrun:-0.000002 at "},
		{"within the hold", 1_000, 1_000, "0.00001", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			f.landCharging(t, test.feeSat, test.heldSat)
			f.settleAsRuntime(t)
			incidents := "-"
			if test.incidents != "" {
				incidents = test.incidents + f.treasury
			}
			if got, want := f.feeSettlement(t), "confirmed postings=network_fee:"+test.fee+
				",principal:0.005 incidents="+incidents; got != want {
				t.Fatalf("the payout is\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// Without a wallet of ours to name the overrun at, and for a fee of zero no Bitcoin transaction pays, settlement stops.
func TestABitcoinFeeThatCannotBePostedIsRefused(t *testing.T) {
	t.Parallel()
	t.Run("no treasury wallet", func(t *testing.T) {
		t.Parallel()
		f := newOutboundFixture(t)
		f.landCharging(t, 1_200, 1_000)
		if err := f.trySettleAsRuntime(t); !errors.Is(err, outbound.ErrFeeOverrunUnnamed) {
			t.Fatalf("settle = %v, want ErrFeeOverrunUnnamed", err)
		}
		if got, want := f.feeSettlement(t), "broadcast postings=- incidents=-"; got != want {
			t.Fatalf("the refused payout is %s, want %s", got, want)
		}
	})
	t.Run("zero", func(t *testing.T) {
		t.Parallel()
		f := newOutboundFixture(t)
		mustExec(t, f.db, `ALTER TABLE bitcoin_transaction_intents
			DROP CONSTRAINT ck_bitcoin_transaction_intents_amounts,
			DROP CONSTRAINT ck_bitcoin_transaction_intents_relay_floor`)
		f.landCharging(t, 0, 1_000)
		if err := f.trySettleAsRuntime(t); !errors.Is(err, outbound.ErrSettlementRefused) ||
			!strings.Contains(err.Error(), `invalid settled Bitcoin network_fee amount "0"`) {
			t.Fatalf("settle = %v, want the zero fee refused", err)
		}
		if got, want := f.feeSettlement(t), "broadcast postings=- incidents=-"; got != want {
			t.Fatalf("the refused payout is %s, want %s", got, want)
		}
	})
}
