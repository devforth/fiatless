package bitcoinoutbound

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The payment that made the coin waits for the shop's answer, as its confirmation writes it.
func (f *outboundFixture) holdCoin(t *testing.T, coin uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount)
		SELECT coin.blockchain_id, coin.chain_transaction_id, deposit.id, ?, coin.amount_sat / 100000000.0
		  FROM bitcoin_utxos AS coin
		  JOIN deposit_wallets AS deposit ON deposit.address = coin.address AND deposit.blockchain_id = coin.blockchain_id
		 WHERE coin.id = ?`, f.assetID, coin)
}

// The coins a consolidation holds, as the addresses they sit at.
func (f *outboundFixture) consolidated(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT coalesce(string_agg(address, ',' ORDER BY address), '') FROM bitcoin_utxos
		WHERE blockchain_id = ? AND status = 'reserved'`, f.blockchainID)
}

// Every coin at an address with a held payment stays; the other addresses' coins are gathered. A release frees them.
func TestAConsolidationLeavesTheCoinsOfAHeldPayment(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin, held := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.moreDepositCoins(t, held, 1, 300_000)
	_, free := f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	f.holdCoin(t, coin)
	f.sweepCycles(t, f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}), 1)
	if got := f.consolidated(t); got != free {
		t.Fatalf("the run holds coins at %q, want the free address %s alone", got, free)
	}
}

// A held payment a reorg took and that confirms again still holds its coin: its state decides only once it is off chain.
func TestAHeldBitcoinPaymentThatConfirmsAgainStaysClosed(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin, _ := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.holdCoin(t, coin)
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'detected', confirmed_at = NULL, current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count, progress_percent = 0
		 WHERE id = ?`, f.chainTxID)
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	f.sweepCycles(t, worker, 1)
	if got := f.consolidated(t); got != "" {
		t.Fatalf("the run holds coins at %s, want none", got)
	}
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
	f.sweepCycles(t, worker, 1)
	if got := f.consolidated(t); got == "" {
		t.Fatal("after the release the coin is still left")
	}
}

// A coin whose transaction still has late work waits for it: that work decides whether the payment is held.
func TestAConsolidationLeavesACoinWhosePaymentHasLateWork(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	mustExec(t, f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id) VALUES (?, ?)`,
		f.chainTxID, f.blockchainID)
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	f.sweepCycles(t, worker, 1)
	if got := f.consolidated(t); got != "" {
		t.Fatalf("the run holds coins at %s before the payment's late work is done, want none", got)
	}
	mustExec(t, f.db, `DELETE FROM late_work_transactions`)
	f.sweepCycles(t, worker, 1)
	if got := f.consolidated(t); got == "" {
		t.Fatal("after the late work the coin is still left")
	}
}
