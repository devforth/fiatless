package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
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
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				max_attempts, next_attempt_at, requested_by, created_at, updated_at)
			SELECT ?, ?, asset.id, 'sweep', ?, ?, 21000, 1, 'address', ?,
			       'normal', 'queued', 20, stamp.at, 'money not moving test', stamp.at, stamp.at
			  FROM stamp, chain_assets AS asset
			 WHERE asset.id = ?`,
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
				       failure_message = 'money not moving test',
				       completed_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, ago.Seconds(), id)
		default:
			t.Fatalf("unsupported sweep status %q", status)
		}
	})
	return id
}

// A gas top-up of the native asset from the treasury to wallet, created createdAgo: queued, or broadcast or failed ago.
func (n *moneyNetwork) gasTopUp(t *testing.T, wallet moneyWallet, status string, createdAgo, ago time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, max_attempts, next_attempt_at, requested_by, created_at,
				updated_at)
			SELECT ?, ?, asset.id, 'gas_top_up', 1, 'address', ?, 'normal',
			       'queued', 10, stamp.at, 'money not moving test', stamp.at, stamp.at
			  FROM stamp, chain_assets AS asset
			 WHERE asset.id = ?`, createdAgo.Seconds(), id, n.blockchainID, wallet.address, n.assetID)
		switch status {
		case "queued":
		case "broadcast":
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = 'broadcast', next_attempt_at = NULL, tx_hash = ?,
				       broadcast_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, n.hash(), ago.Seconds(), id)
		case "failed":
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = 'failed', next_attempt_at = NULL, failure_code = 'money_test',
				       failure_message = 'money not moving test',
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
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				max_attempts, next_attempt_at, failure_code, failure_message, requested_by,
				completed_at, created_at, updated_at)
			SELECT md5(? || ':sweep:' || i)::uuid, ?, asset.id, 'sweep',
			       md5(? || ':deposit:' || i)::uuid, '0x' || lpad(to_hex(1000000 + i), 40, '0'), 21000, 1,
			       'address', ?, 'normal', 'failed', 20, NULL, 'sweep_stale', 'money history', 'money history',
			       now() - interval '1 minute', now() - interval '2 minutes', now() - interval '1 minute'
			  FROM generate_series(1, ?) AS i, chain_assets AS asset
			 WHERE asset.id = ?`, seed, n.blockchainID, seed, moneyTreasury, size, n.assetID)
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
	n.overTheFeeLimit(t, n.gasTopUp(t, n.depositWallet(t), "queued", time.Hour, 0))
	n.gasTopUp(t, n.depositWallet(t), "broadcast", 3*time.Hour, 2*time.Hour)

	rendered := renderAsRuntime(t, db, nil)
	network := fmt.Sprintf(`network="%s",network_id="%s"`, n.code(), n.blockchainID)
	for _, gauge := range []struct {
		series      string
		want, slack float64
	}{
		{`fiatless_withdrawals{kind="payout",status="queued"}`, 2, 0},
		{`fiatless_withdrawals{kind="sweep",status="queued"}`, 1, 0},
		{`fiatless_withdrawals{kind="gas_top_up",status="queued"}`, 1, 0},
		{`fiatless_withdrawals{kind="payout",status="broadcast"}`, 1, 0},
		{`fiatless_withdrawals{kind="sweep",status="broadcast"}`, 1, 0},
		{`fiatless_withdrawals{kind="gas_top_up",status="broadcast"}`, 1, 0},
		{`fiatless_withdrawals_over_the_fee_limit{kind="payout",` + network + `}`, 1, 0},
		{`fiatless_withdrawals_over_the_fee_limit{kind="sweep",` + network + `}`, 1, 0},
		{`fiatless_withdrawals_over_the_fee_limit{kind="gas_top_up",` + network + `}`, 1, 0},
		{`fiatless_withdrawal_unlanded_seconds{kind="payout",` + network + `}`, (3 * time.Hour).Seconds(), ageSlack},
		{`fiatless_withdrawal_unlanded_seconds{kind="sweep",` + network + `}`, time.Hour.Seconds(), ageSlack},
		{`fiatless_withdrawal_unlanded_seconds{kind="gas_top_up",` + network + `}`, (2 * time.Hour).Seconds(), ageSlack},
	} {
		requireGauge(t, rendered, gauge.series, gauge.want, gauge.slack)
	}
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

// The approval's gauges and limits count USD values, approvals and payouts that wait for one: the schema lets no sweep
// and no gas top-up hold any of them.
func TestNoInternalMoveHoldsAUSDValueOrAnApproval(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	wallet := n.depositWallet(t)
	for kind, id := range map[string]uuid.UUID{
		"sweep":      n.sweep(t, wallet, "queued", time.Hour, 0, "", ""),
		"gas top-up": n.gasTopUp(t, wallet, "queued", time.Hour, 0),
	} {
		for column, constraint := range map[string]string{
			"usd_value = 1":            "ck_withdrawals_usd_value",
			"approval_reason = 'held'": "ck_withdrawals_approval",
		} {
			testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
				testutil.RequireRefusal(t, tx.SavePoint("held").Exec(`UPDATE withdrawals SET `+column+` WHERE id = ?`, id).Error,
					"23514", constraint, "a "+kind+" with "+column)
				tx.RollbackTo("held")
			})
		}
	}
}
