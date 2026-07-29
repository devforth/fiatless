package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestAnAmbiguousSendWhoseOriginalConfirmsIsAdopted is audit finding P0.6.
//
// The reachable sequence: the node's reply to the first send is lost, so the
// lane records an unknown outcome and requeues — correctly, because a retry
// spends the same outpoints and the chain admits at most one of them. Then the
// FIRST transaction confirms. Canonical ingestion marks its coins spent and
// consumes the reservation, and from that moment there was no forward path at
// all: settlement claimed `broadcast` and `confirming`, and a retry could not
// re-sign because migration 42 refuses a second intent over different coins.
//
// The recipient had been paid, the project's holds were still live against that
// payment, and the withdrawal said queued. Forever.
func TestAnAmbiguousSendWhoseOriginalConfirmsIsAdopted(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	sent, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), sent, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s after an unknown send, want queued", got)
	}

	// The transaction that was actually sent confirms.
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	// There is no other way out, and this is the whole finding. A fresh signing
	// finds no active reservation and migration 42 refuses coins that are not the
	// ones already signed over.
	stranded := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), stranded.Lease, f.signer, f.request()); err == nil {
		t.Fatal("a withdrawal whose coins are already spent signed a second transaction")
	}
	if err := f.store.ReleaseClaim(
		context.Background(), stranded.Lease, 0, CodeSigningFailed); err != nil {
		t.Fatalf("release the failed retry claim: %v", err)
	}

	// Through the worker: an adoption nothing calls looks exactly like a lane
	// with nothing to adopt.
	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("adopt the landed transaction: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s after adoption, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != sent.TxID {
		t.Fatalf("withdrawal carries %s, want the transaction that landed %s", got, sent.TxID)
	}

	// And it settles, which is the point: the money moved, so the ledger has to
	// say so and the holds have to become postings.
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "0" {
		t.Fatalf("%s holds are still live after settlement", got)
	}

	// Exactly ONE payment left the treasury. Adoption must never be a second one.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("%s signed Bitcoin transactions for one withdrawal", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'spent'`, f.blockchainID); got != "1" {
		t.Fatalf("%s coins were spent, want the single reserved one", got)
	}
}

// TestAConflictedRetryStillAdoptsTheOriginal is the same finding with the shape
// it actually takes in production: the second attempt is not lost, it is REFUSED
// by the node because the node still holds the first one. The withdrawal's
// recorded hash is then the transaction that can never confirm.
//
// Adoption must follow the transaction that landed rather than the hash the row
// happens to remember, which is why it considers every intent of the withdrawal
// and not the newest.
func TestAConflictedRetryStillAdoptsTheOriginal(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	first := f.claim(t)
	original, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), original, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("first broadcast: %v", err)
	}

	// A fee bump over the same coins, refused as a mempool conflict.
	second := f.claim(t)
	bumped := f.request()
	bumped.FeeRateSatPerVByte = 40
	conflicting, err := f.store.PrepareSignedTransaction(
		context.Background(), second.Lease, f.signer, bumped)
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if conflicting.TxID == original.TxID {
		t.Fatal("the fee bump produced the same transaction; the test proves nothing")
	}
	if _, err := f.store.Broadcast(context.Background(), conflicting, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("txn-mempool-conflict")
		}); err != nil {
		t.Fatalf("second broadcast: %v", err)
	}

	// The ORIGINAL confirms.
	f.observeSpend(t, original.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("adopt the original: %v", err)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != original.TxID {
		t.Fatalf("adopted %s, want the original %s (the bumped one was %s)",
			got, original.TxID, conflicting.TxID)
	}
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	// The fee posted must be the ORIGINAL's, not the bump's: no miner took the
	// higher figure.
	posted := f.scalar(t, `
		SELECT amount::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'`, f.withdrawalID)
	originalFee := f.scalar(t, `
		SELECT (fee_sat::numeric / 100000000)::text FROM bitcoin_transaction_intents
		 WHERE withdrawal_id = ? AND txid = ?`, f.withdrawalID, original.TxID)
	if !strings.HasPrefix(originalFee, strings.TrimRight(posted, "0")) &&
		posted != originalFee {
		t.Fatalf("posted fee %s, want the landed transaction's %s", posted, originalFee)
	}
}

// TestAdoptionLeavesALiveSigningAlone. A worker inside Broadcast right now owns
// that transition; stealing it would race two writers onto one row.
func TestAdoptionLeavesALiveSigningAlone(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution, err := f.store.Claim(context.Background(), "worker-that-is-alive",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	sent, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The transaction is already visible on chain, but its worker still holds a
	// live lease.
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	if _, err := f.store.AdoptLandedTransaction(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrNothingLanded) {
		t.Fatalf("adoption returned %v for a live signing lease, want ErrNothingLanded", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing" {
		t.Fatalf("withdrawal is %s; adoption stole a live lease", got)
	}
}

// TestAdoptionRefusesATransactionThisWithdrawalDidNotSign. The evidence has to
// be the exact hash, or an adoption would attach a withdrawal to a transfer it
// never made.
func TestAdoptionRefusesATransactionThisWithdrawalDidNotSign(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request()); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.store.ReleaseClaim(
		context.Background(), execution.Lease, 0, CodeSigningFailed); err != nil {
		t.Fatalf("requeue: %v", err)
	}

	// Some other transaction lands, spending the same coins. It is NOT this
	// withdrawal's, so nothing here can say the payee was the destination.
	f.observeSpend(t, "0x"+strings.Repeat("9f", 32), []string{"0x" + nonPalindromicTxID + ":0"})

	if _, err := f.store.AdoptLandedTransaction(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrNothingLanded) {
		t.Fatalf("adoption returned %v for a foreign spend, want ErrNothingLanded", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s; a foreign spend was adopted as its own", got)
	}
}

// awaitLapsedSigningLease waits for a signing lease to expire on its own.
//
// It cannot be backdated: migration 8 fences a running withdrawal's lease so
// nobody — including a repair — can shorten one out from under the worker that
// holds it. That fence is the reason the state is safe, so a fixture that
// worked around it would be testing a database this deployment does not have.
// The wait therefore asks the DATABASE whether the lease has lapsed, never the
// test's own clock, which the comparison does not use.
func (f *outboundFixture) awaitLapsedSigningLease(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if f.scalar(t, `
			SELECT (lease_expires_at <= clock_timestamp())::text
			  FROM withdrawals WHERE id = ?`, f.withdrawalID) == "true" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the signing lease did not lapse; adoption claims only an expired one")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAnExpiredSigningWhoseTransactionLandedIsAdoptedAndSettlesOnce is R3's
// positive expiry case, and the counterpart to TestAdoptionLeavesALiveSigningAlone.
//
// The worker signed, and then died — before broadcasting, or after broadcasting
// but before it could record the outcome. Either way the row says `signing`
// with a lease nobody holds, and the exact transaction it signed is on chain
// spending the coins that withdrawal reserved. Bitcoin makes this permanent
// rather than transient: a signed transaction never expires, so the coins can
// never be re-signed over, and migration 42 refuses a second intent across
// different coins. Without adoption the recipient is paid, the project's holds
// stay live against that payment, and the withdrawal stays `signing` forever.
//
// The refusal that protects a LIVE lease is what makes this the interesting
// case: the two differ only by whose lease it is, so a guard written slightly
// too wide strands every payment a crashed worker signed.
func TestAnExpiredSigningWhoseTransactionLandedIsAdoptedAndSettlesOnce(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	// A short lease, because it has to lapse for real: long enough to sign under,
	// short enough that the test is not waiting on it.
	execution, err := f.store.Claim(context.Background(), "worker-that-dies",
		[]uuid.UUID{f.blockchainID}, time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	sent, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The worker is gone. Its lease lapses, and the transaction it signed lands
	// and spends the reserved coin.
	f.awaitLapsedSigningLease(t)
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	// The STORE call, not the worker loop: the worker also reclaims an expired
	// lease back to `queued`, and a withdrawal adopted after that reclaim proves
	// only the queued branch. Adoption's own expired-`signing` predicate is what
	// stands between a crashed worker's payment and a row stuck forever, and the
	// only way to see it is to ask adoption directly — the same call the
	// live-lease refusal above makes.
	adopted, err := f.store.AdoptLandedTransaction(
		context.Background(), []uuid.UUID{f.blockchainID})
	if err != nil {
		t.Fatalf("adopt the landed transaction from an expired signing: %v", err)
	}
	if adopted.WithdrawalID != f.withdrawalID || adopted.TxID != sent.TxID {
		t.Fatalf("adoption took %+v, want withdrawal %s over the transaction it signed %s",
			adopted, f.withdrawalID, sent.TxID)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s after adoption, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != sent.TxID {
		t.Fatalf("withdrawal carries %s, want the transaction that landed %s", got, sent.TxID)
	}

	if err := f.store.SettleNext(context.Background(), "settler-expired"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "0" {
		t.Fatalf("%s holds are still live after settlement", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed'`, f.withdrawalID); got != "2" {
		t.Fatalf("consumed holds = %s, want the principal and fee this payment spent", got)
	}

	// Settling twice must not pay twice. SettleNext is a worker loop, so it runs
	// again as a matter of course.
	if err := f.store.SettleNext(context.Background(), "settler-expired"); err != nil &&
		!errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("second settlement pass: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings after a second pass = %s, want the same 2", got)
	}

	// Exactly one payment left the treasury, over exactly one coin.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("%s signed Bitcoin transactions for one withdrawal", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'spent'`, f.blockchainID); got != "1" {
		t.Fatalf("%s coins were spent, want the single reserved one", got)
	}
}
