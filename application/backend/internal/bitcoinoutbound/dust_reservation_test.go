package bitcoinoutbound

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
)

// count coins of sats at address, each paid by a transaction of its own an hour ago.
func (f *outboundFixture) dustStorm(t *testing.T, address string, count int, sats int64) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT md5(? || i)::uuid, blockchain_id, '0x' || encode(sha256((? || i)::bytea), 'hex'), inclusion_block_id,
		       inclusion_position, inclusion_block_hash, 'confirmed', effective_policy_id, effective_policy_version,
		       'count', 1, 1, 0, 100, now() - interval '1 hour', now(), false, now() - interval '1 hour', now()
		  FROM chain_transactions, generate_series(1, ?) AS i WHERE id = ?`, address, address, count, f.chainTxID)
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status, created_at, updated_at)
		SELECT gen_random_uuid(), model.blockchain_id, '0x' || encode(sha256((? || i)::bytea), 'hex'), 0,
		       model.address, model.script_pubkey, ?, model.observed_block_id, model.observed_position,
		       md5(? || i)::uuid, 'available', now() - interval '1 hour', now()
		  FROM (SELECT * FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ? LIMIT 1) AS model,
		       generate_series(1, ?) AS i`, address, sats, address, f.blockchainID, address, count)
}

// Statistics of a young network, from before the storm: every table here looks tiny, and stays so.
func (f *outboundFixture) freezeYoungStatistics(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "bitcoin_utxos"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
}

// Attacker-sized: 156,000 dust coins, each from a transaction of its own, at a deposit address or at the treasury.
// Whatever plan the young network's statistics choose, a cycle claims and reserves well inside its lease, holds back
// every payout the coins cannot fund, and the treasury overview prices the coins, all inside the same budget.
func TestACycleReservesItsCoinsUnderADustStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 156,000 coins")
	}
	budget := LeaseDuration / 4

	t.Run("a consolidation takes its coins", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, address := f.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
		f.freezeYoungStatistics(t)
		f.dustStorm(t, address, 156_000, 300)
		worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 1})
		if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started := time.Now()
		if err := worker.SweepNext(ctx, f.sweepSettings()); err != nil {
			t.Fatalf("the consolidation's cycle after %s: %v", time.Since(started), err)
		}
		t.Logf("the consolidation took its coins from 156,000 in %s", time.Since(started))
		if got := f.scalar(t, `
			SELECT run.status || '/' || intent.input_count FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_sweep_intents AS intent ON intent.run_id = run.id`); got != "broadcast/200" {
			t.Fatalf("the run is %s, want broadcast/200", got)
		}
	})

	t.Run("fifty payouts the treasury's dust cannot fund wait, its coins read once per cycle", func(t *testing.T) {
		f := newOutboundFixture(t)
		for range 49 {
			f.seedWithdrawal(t, "0.005")
		}
		// The treasury's real coin pays none of them, and its dust only costs (580 sat a coin at 10 sat/vB). On statistics
		// that saw only the real coin, a gate read once per payout passed the budget.
		f.fund(t, "0x"+nonPalindromicTxID, 0, 100_000)
		f.freezeYoungStatistics(t)
		f.dustStorm(t, f.treasury, 156_000, 330)
		worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started := time.Now()
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("the payouts' cycle after %s: %v", time.Since(started), err)
		}
		t.Logf("50 payouts were held back past 156,000 dust coins in %s", time.Since(started))
		if got := f.scalar(t, `
			SELECT count(*) FILTER (WHERE status = 'queued' AND last_error = ?) || '/' || count(*) FROM withdrawals
			 WHERE blockchain_id = ?`, string(CodeTreasuryFundsInsufficient), f.blockchainID); got != "50/50" {
			t.Fatalf("held back with the treasury's code / payouts = %s, want 50/50", got)
		}
	})

	t.Run("the treasury overview prices the coins past the treasury's dust", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
		metaID := uuid.New()
		mustExec(t, f.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
			metaID, f.treasury, f.blockchainID)
		mustExec(t, f.db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0', now(), now())`, uuid.New(), f.treasury, metaID)
		f.freezeYoungStatistics(t)
		f.dustStorm(t, f.treasury, 156_000, 330)
		fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
			ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started := time.Now()
		networks, err := treasurycustody.Overview(ctx, f.db, f.worker(t, &stubNode{}, fees).PayoutCeilings())
		if err != nil {
			t.Fatalf("the treasury overview after %s: %v", time.Since(started), err)
		}
		t.Logf("the treasury overview priced 156,000 dust coins in %s", time.Since(started))
		payable := ""
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == f.assetID {
					payable = asset.Payable
				}
			}
		}
		// The 900,000 sat coin pays; the dust only costs.
		if payable == "" || payable == "0" {
			t.Fatalf("ready to pay out = %q, want the real coin's figure", payable)
		}
	})

	t.Run("a payout is claimed and funded past the treasury's dust", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
		f.freezeYoungStatistics(t)
		f.dustStorm(t, f.treasury, 156_000, 330)
		worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started := time.Now()
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("the payout's cycle after %s: %v", time.Since(started), err)
		}
		t.Logf("the payout was claimed and funded past 156,000 dust coins in %s", time.Since(started))
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
			t.Fatalf("the payout is %s, want broadcast", got)
		}
	})
}
