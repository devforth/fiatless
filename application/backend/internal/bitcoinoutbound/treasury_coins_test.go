package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The coins the transaction has read so far, plus the backend's earlier reads not yet flushed to the shared stats: count
// from a baseline taken in the same transaction.
func coinReads(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var rows int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = 'bitcoin_utxos'`).Row().Scan(&rows); err != nil {
		t.Fatalf("count the transaction's coin reads: %v", err)
	}
	return rows
}

// Attacker-sized: 20,000 dust coins at the treasury, on statistics of a young network. The gate, the treasury page and
// a payout's selection read the treasury's coins largest first by address (idx_bitcoin_utxos_address, migration 126),
// as many as each takes: by network or by address alone, each read every coin and sorted them (25.9 s for 500 held
// payouts past 1,000,000).
func TestTheTreasurysCoinsAreReadLargestFirstByAddress(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("seeds 20,000 coins")
	}
	f := newOutboundFixture(t)
	for range 49 {
		f.seedWithdrawal(t, "0.005")
	}
	f.fund(t, nonPalindromicTxID, 0, 100_000)
	f.walletMetaID = uuid.New()
	testutil.SeedCustodyRoot(t, f.db, f.walletMetaID, f.blockchainID, f.treasury)
	f.freezeYoungStatistics(t)
	f.dustStorm(t, f.treasury, 20_000, 330)
	fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	gate := feeGate{rate: 10, inputVBytes: worker.inputVBytes}
	// Each read, the coins it took, in a transaction of its own.
	read := func(name string, limit int64, run func(tx *gorm.DB) error) {
		t.Helper()
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			before := coinReads(t, tx)
			if err := run(tx); err != nil {
				return err
			}
			if rows := coinReads(t, tx) - before; rows > limit {
				t.Errorf("%s read %d of the treasury's 20,001 coins, want at most %d", name, rows, limit)
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	read("the gate's mark", 2*maxSelectedInputs, func(tx *gorm.DB) error {
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		return store.markHeldBack(context.Background(), []uuid.UUID{f.blockchainID}, gate)
	})
	read("the gate's claim", 2*maxSelectedInputs, func(tx *gorm.DB) error {
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		if _, err := store.claimFundable(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute,
			gate); !errors.Is(err, ErrNoWork) {
			t.Errorf("the claim over 50 payouts the coins cannot fund = %v, want no work", err)
		}
		return nil
	})
	read("the treasury page", 2*maxSelectedInputs, func(tx *gorm.DB) error {
		_, err := treasurycustody.Overview(context.Background(), tx, f.worker(t, &stubNode{}, fees).PayoutCeilings())
		return err
	})
	if got := f.scalar(t, `
		SELECT count(*) FILTER (WHERE last_error = ?) || '/' || count(*) FROM withdrawals WHERE blockchain_id = ?`,
		string(CodeTreasuryFundsInsufficient), f.blockchainID); got != "50/50" {
		t.Fatalf("held back with the treasury's code / payouts = %s, want 50/50", got)
	}

	// A coin that funds one: its selection reads at most the window it locks.
	f.fund(t, nonPalindromicTxID, 1, 900_000)
	ctx, cancel := context.WithTimeout(context.Background(), LeaseDuration/4)
	defer cancel()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := coinReads(t, tx)
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		paying, err := NewWorker(store, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, f.signer, WorkerConfig{
			Owner: "worker-1", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
			RetryDelay: time.Second, ProviderID: "bitcoin-core",
		})
		if err != nil {
			return err
		}
		if err := paying.ProcessNext(ctx); err != nil {
			return err
		}
		if rows := coinReads(t, tx) - before; rows > 4*maxSelectedInputs {
			t.Errorf("the funded payout's cycle read %d of the treasury's 20,002 coins", rows)
		}
		return nil
	}); err != nil {
		t.Fatalf("the funded payout's cycle: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE status = 'broadcast'`); got != "1" {
		t.Fatalf("broadcast payouts = %s, want 1", got)
	}
}
