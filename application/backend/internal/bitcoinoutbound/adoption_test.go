package bitcoinoutbound

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAnAmbiguousSendWhoseOriginalConfirmsIsAdopted(t *testing.T) {
	t.Parallel()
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

	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	// A fresh signing must fail: no active reservation, and the schema refuses other coins.
	stranded := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), stranded.Lease, f.signer, f.request()); err == nil {
		t.Fatal("a withdrawal whose coins are already spent signed a second transaction")
	}
	if err := f.store.ReleaseClaim(
		context.Background(), stranded.Lease, 0, CodeSigningFailed); err != nil {
		t.Fatalf("release the failed retry claim: %v", err)
	}

	// Through the worker: an adoption nothing calls would look like a lane with nothing to adopt.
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

func TestAConflictedRetryStillAdoptsTheOriginal(t *testing.T) {
	t.Parallel()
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

// A cheaper retry must not shrink the hold: the dearer original may be the one that lands.
func TestACheaperRetryKeepsTheDearerFeeHeldAndTheOriginalSettles(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	ctx := context.Background()

	// Two answers lost, the second cheaper than the first; the first is the one that lands.
	var original PreparedTransaction
	for index, rate := range []int64{40, 20} {
		claimed := f.claim(t)
		request := f.request()
		request.FeeRateSatPerVByte = rate
		prepared, err := f.store.PrepareSignedTransaction(ctx, claimed.Lease, f.signer, request)
		if err != nil {
			t.Fatalf("prepare at %d sat/vB: %v", rate, err)
		}
		if index == 0 {
			original = prepared
		}
		if _, err := f.store.Broadcast(ctx, prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) {
				return SendAmbiguous, "", errors.New("connection reset")
			}); err != nil {
			t.Fatalf("broadcast at %d sat/vB: %v", rate, err)
		}
	}

	second := f.claim(t)
	cheaper, err := f.store.PrepareSignedTransaction(ctx, second.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if cheaper.FeeSat >= original.FeeSat {
		t.Fatalf("the retry signed %d sat against the original's %d; the test needs it cheaper",
			cheaper.FeeSat, original.FeeSat)
	}
	held := func() string {
		return f.scalar(t, `
			SELECT (amount * 100000000)::bigint::text FROM withdrawal_reservations
			 WHERE withdrawal_id = ? AND status = 'active' AND purpose = 'network_fee'`, f.withdrawalID)
	}
	if got := held(); got != strconv.FormatInt(original.FeeSat, 10) {
		t.Fatalf("the fee hold is %s sat after a cheaper retry, want the dearer original's %d", got, original.FeeSat)
	}
	if _, err := f.store.Broadcast(ctx, cheaper, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("insufficient fee, rejecting replacement")
		}); err != nil {
		t.Fatalf("second broadcast: %v", err)
	}

	f.observeSpend(t, original.TxID, []string{"0x" + nonPalindromicTxID + ":0"})
	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("adopt the original: %v", err)
	}
	if err := worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the original: %v", err)
	}
	if got := f.scalar(t, `
		SELECT w.status || '/' || (SELECT (p.amount * 100000000)::bigint FROM project_asset_postings AS p
		                            WHERE p.withdrawal_id = w.id AND p.role = 'network_fee')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != "confirmed/"+strconv.FormatInt(original.FeeSat, 10) {
		t.Fatalf("paid payout is %s, want confirmed with the landed fee %d posted", got, original.FeeSat)
	}

	// Settlement takes the oldest consumed reservation first, so a stuck one would block this one too.
	f.fund(t, "0x"+nonPalindromicTxID, 1, 400_000)
	later := f.seedWithdrawal(t, "0.001")
	claimed := f.claim(t)
	if claimed.Lease.WithdrawalID != later {
		t.Fatalf("claimed %s, want the later payout %s", claimed.Lease.WithdrawalID, later)
	}
	sent, err := f.store.PrepareSignedTransaction(ctx, claimed.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("later prepare: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, sent, 0,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, sent.TxID, nil }); err != nil {
		t.Fatalf("later broadcast: %v", err)
	}
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":1"})
	if err := worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the later payout: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, later); got != "confirmed" {
		t.Fatalf("the later payout is %s, want confirmed", got)
	}
}

func TestAdoptionLeavesALiveSigningAlone(t *testing.T) {
	t.Parallel()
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

func TestAdoptionRefusesATransactionThisWithdrawalDidNotSign(t *testing.T) {
	t.Parallel()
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

// Leases cannot be backdated (the schema fences them), so wait on the database clock.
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

func TestAnExpiredSigningWhoseTransactionLandedIsAdoptedAndSettlesOnce(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	// Short enough to lapse for real, long enough to sign under.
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
	f.awaitLapsedSigningLease(t)
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	// The store call, not the worker: the worker would requeue the expired lease first and test only the queued branch.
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
