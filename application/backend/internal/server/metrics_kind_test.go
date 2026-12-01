package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"
)

// A native sweep from wallet created createdAgo, as its lane left it: queued (waiting on lastError when set), broadcast
// as hash ago, or failed ago. Its lifecycle's guards are not what a gauge reads.
func (n *moneyNetwork) sweep(
	t *testing.T, wallet moneyWallet, status string, createdAgo, ago time.Duration, hash, lastError string,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
				max_attempts, next_attempt_at, requested_by, created_at, updated_at)
			SELECT ?, ?, state.chain_asset_id, state.allowlist_revision, 'sweep', ?, ?, 21000, 1, '1', 'address', ?,
			       'normal', 'queued', 20, stamp.at, 'money not moving test', stamp.at, stamp.at
			  FROM stamp, chain_asset_states AS state
			 WHERE state.chain_asset_id = ?`,
			createdAgo.Seconds(), id, n.blockchainID, wallet.depositID, wallet.address, moneyTreasury, n.assetID)
		switch status {
		case "queued":
			if lastError != "" {
				testutil.MustExec(t, tx, `UPDATE withdrawals SET last_error = ?, last_error_at = now() WHERE id = ?`,
					lastError, id)
			}
		case "broadcast":
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = 'broadcast', next_attempt_at = NULL, tx_hash = ?,
				       broadcast_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, hash, ago.Seconds(), id)
		case "failed":
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = 'failed', next_attempt_at = NULL, failure_code = 'money_test',
				       failure_message = 'money not moving test', failure_retryable = false,
				       completed_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, ago.Seconds(), id)
		default:
			t.Fatalf("unsupported sweep status %q", status)
		}
	})
	return id
}

// A gas top-up of the native asset from the treasury to wallet, created createdAgo: queued, or failed ago.
func (n *moneyNetwork) gasTopUp(t *testing.T, wallet moneyWallet, status string, createdAgo, ago time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, max_attempts, next_attempt_at, requested_by, created_at,
				updated_at)
			SELECT ?, ?, state.chain_asset_id, state.allowlist_revision, 'gas_top_up', 1, '1', 'address', ?, 'normal',
			       'queued', 10, stamp.at, 'money not moving test', stamp.at, stamp.at
			  FROM stamp, chain_asset_states AS state
			 WHERE state.chain_asset_id = ?`, createdAgo.Seconds(), id, n.blockchainID, wallet.address, n.assetID)
		switch status {
		case "queued":
		case "failed":
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = 'failed', next_attempt_at = NULL, failure_code = 'money_test',
				       failure_message = 'money not moving test', failure_retryable = false,
				       completed_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, ago.Seconds(), id)
		default:
			t.Fatalf("unsupported gas top-up status %q", status)
		}
	})
	return id
}

// A failed sweep from each of history's size deposit wallets, finished a minute ago: newer than every payout it
// leaves, so a payout's read that walks the finished rows reads past them all.
func (n *moneyNetwork) finishedSweeps(t *testing.T, size int) {
	t.Helper()
	seed := n.blockchainID.String()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
				max_attempts, next_attempt_at, failure_code, failure_message, failure_retryable, requested_by,
				completed_at, created_at, updated_at)
			SELECT md5(? || ':sweep:' || i)::uuid, ?, state.chain_asset_id, state.allowlist_revision, 'sweep',
			       md5(? || ':deposit:' || i)::uuid, '0x' || lpad(to_hex(1000000 + i), 40, '0'), 21000, 1, '1',
			       'address', ?, 'normal', 'failed', 20, NULL, 'sweep_stale', 'money history', false, 'money history',
			       now() - interval '1 minute', now() - interval '2 minutes', now() - interval '1 minute'
			  FROM generate_series(1, ?) AS i, chain_asset_states AS state
			 WHERE state.chain_asset_id = ?`, seed, n.blockchainID, seed, moneyTreasury, size, n.assetID)
	})
}

// A sweep shares the withdrawals table: every withdrawal gauge names the kind it counts, so a payout alert reads
// payouts alone.
func TestEveryWithdrawalGaugeNamesItsKind(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	n.payout(t, "queued", time.Hour, 0, "")
	n.overTheFeeLimit(t, n.payout(t, "queued", time.Hour, 0, ""))
	// A sweep defers over its own fee cap, unwritten.
	n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", outbound.FeeAboveLimitCode)
	n.payout(t, "broadcast", 4*time.Hour, 3*time.Hour, n.hash())
	n.sweep(t, n.depositWallet(t), "broadcast", 2*time.Hour, time.Hour, n.hash(), "")

	rendered := renderAsRuntime(t, db, nil)
	network := fmt.Sprintf(`network="%s",network_id="%s"`, n.code(), n.blockchainID)
	for _, gauge := range []struct {
		series      string
		want, slack float64
	}{
		{`fiatless_withdrawals{kind="payout",status="queued"}`, 2, 0},
		{`fiatless_withdrawals{kind="sweep",status="queued"}`, 1, 0},
		{`fiatless_withdrawals{kind="payout",status="broadcast"}`, 1, 0},
		{`fiatless_withdrawals{kind="sweep",status="broadcast"}`, 1, 0},
		{`fiatless_withdrawals_over_the_fee_limit{kind="payout",` + network + `}`, 1, 0},
		{`fiatless_withdrawals_over_the_fee_limit{kind="sweep",` + network + `}`, 1, 0},
		{`fiatless_withdrawal_unlanded_seconds{kind="payout",` + network + `}`, (3 * time.Hour).Seconds(), ageSlack},
		{`fiatless_withdrawal_unlanded_seconds{kind="sweep",` + network + `}`, time.Hour.Seconds(), ageSlack},
	} {
		requireGauge(t, rendered, gauge.series, gauge.want, gauge.slack)
	}
}

// A token held over its fee limit holds the treasury's payouts; a sweep prices its own fee at its claim and waits on
// no hold, so the hold's count leaves it out.
func TestTheFeeLimitHoldCountsNoSweep(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	held := n.payout(t, "queued", time.Hour, 0, "")
	n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", "")
	mustSeed(t, db, `INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until)
		VALUES (?, ?, ?, now() + interval '10 minutes')`, n.blockchainID, n.assetID, held)
	rendered := renderAsRuntime(t, db, nil)
	network := fmt.Sprintf(`network="%s",network_id="%s"`, n.code(), n.blockchainID)
	requireGauge(t, rendered, `fiatless_withdrawals_over_the_fee_limit{kind="payout",`+network+`}`, 1, 0)
	requireNoGauge(t, rendered, `fiatless_withdrawals_over_the_fee_limit{kind="sweep",`+network+`}`)
}

// The payouts lane is a merchant's payouts alone: a sweep that waits is not a payout owed, and one that finishes is no
// payout's progress.
func TestThePayoutsLaneAgesPayoutsAlone(t *testing.T) {
	t.Run("a sweep finishing does not restart a waiting payout's clock", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.payout(t, "queued", 3*time.Hour, 0, "")
		n.sweep(t, n.depositWallet(t), "failed", 4*time.Hour, 10*time.Minute, "", "")
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "payouts"), (3 * time.Hour).Seconds(), ageSlack)
	})
	t.Run("a sweep waiting is no payout owed", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.sweep(t, n.depositWallet(t), "queued", 3*time.Hour, 0, "", "")
		requireNoGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "payouts"))
	})
}
