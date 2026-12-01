package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// Credits the project's native account on the network amount, in whole coins.
func (n *moneyNetwork) fundNative(t *testing.T, amount string) {
	t.Helper()
	mustSeed(t, n.db, `
		INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status)
		VALUES (gen_random_uuid(), ?, ?, 'active') ON CONFLICT DO NOTHING`, n.blockchainID, n.assetID)
	audit := uuid.New()
	mustSeed(t, n.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'money-test', 'balance.seed', 'project_asset_account', ?, '{}'::jsonb, now())`,
		audit, n.blockchainID.String())
	mustSeed(t, n.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit', ?::numeric, ?,
		       'adjustment', 'operator_adjustment', ?, 'money-test', now(), now()
		  FROM project_asset_accounts AS account
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		amount, amount, audit, n.blockchainID, n.assetID)
}

// Each lane leaves a queued sweep unclaimed while the project's native account cannot hold its fee ceiling: the gauge
// counts those, and neither a sweep it can hold, one already sent or failed, nor a payout. The claim side is pinned in
// evmoutbound's TestTheNativeFundsGaugeCountsTheSweepsTheClaimLeavesWaiting.
func TestTheNativeFundsGaugeCountsTheQueuedSweepsTheProjectCannotHold(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	series := fmt.Sprintf(`fiatless_sweeps_waiting_for_native_funds{network="%s",network_id="%s"}`, n.code(),
		n.blockchainID)
	// A planned ceiling, as the sweep's row would carry it from its insert.
	ceiling := func(sweep uuid.UUID, atomic int64) {
		testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET max_fee_atomic = ? WHERE id = ?`, atomic, sweep)
		})
	}

	n.sweep(t, n.depositWallet(t), "failed", time.Hour, time.Hour, "", "")
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
	n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", "")
	// No native account holds its ceiling, so it waits, as the claims read it.
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)

	// 0.05 at 6 decimals holds 50,000; each sweep's ceiling is 21,000 unless set.
	n.fundNative(t, "0.05")
	requireGauge(t, renderAsRuntime(t, db, nil), series, 0, 0)
	short := n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", "")
	ceiling(short, 60000)
	ceiling(n.sweep(t, n.depositWallet(t), "broadcast", time.Hour, time.Hour, n.hash(), ""), 60000)
	ceiling(n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", ""), 50000)
	n.payout(t, "queued", time.Hour, 0, "")
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)

	n.fundNative(t, "0.01")
	requireGauge(t, renderAsRuntime(t, db, nil), series, 0, 0)
}
