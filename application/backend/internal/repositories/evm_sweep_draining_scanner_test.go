package repositories_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// BSC makes a block every 0.45 s, so its scanner is nearly always mid-commit. A native and a two-leg token sweep and
// a payout must all settle through that, and the scanner's back-pressure must spend none of their attempts.
// Behind a step that locks FOR UPDATE a reader waits and must accept the lag it then reads; the scanner's own step
// locks NO KEY UPDATE, and no reader may wait behind that at all.
func TestBSCSweepsAndAPayoutSettleWhileTheScannerDrains(t *testing.T) {
	t.Parallel()
	for _, lock := range []string{"FOR UPDATE", "FOR NO KEY UPDATE"} {
		for _, period := range []time.Duration{450 * time.Millisecond, 250 * time.Millisecond} {
			t.Run(strings.ReplaceAll(lock, " ", "_")+"/"+period.String(), func(t *testing.T) {
				t.Parallel()
				runDrainedLanes(t, lock, period)
			})
		}
	}
}

func runDrainedLanes(t *testing.T, lock string, period time.Duration) {
	t.Helper()
	f := newDrainFixture(t, period, lock)
	payouts := f.payoutWorker(t)
	payout := f.queuePayout(t, "0.05")
	f.scanner.start()
	tally := f.run(2*time.Minute, map[string]func(context.Context) error{
		"payout": payouts.ProcessNext, "payout-settle": payouts.SettleNext,
		"payout-reconcile": payouts.ReconcileNext, "payout-recover": payouts.RecoverExpired,
	}, func() bool { return f.sweepsSettled(t) && f.payoutConfirmed(t, payout.ID) })
	f.scanner.halt()
	steps, lagged, failures := f.scanner.counts()
	report := fmt.Sprintf("scanner: %d steps, %d committed behind the head, %d samples saw a reader wait, "+
		"failures %v\n%s\n%s\ntask errors:\n%s\nwaiting on the checkpoint:\n%s", steps, lagged, f.scanner.waited(),
		failures, f.sweepReport(t), f.payoutReport(t, payout.ID), tally, f.scanner.waitingStatements())
	if lagged == 0 || len(failures) != 0 {
		t.Fatalf("the scanner did not drain as modelled:\n%s", report)
	}
	if !f.sweepsSettled(t) {
		t.Fatalf("the native and the two-leg token sweep did not settle under the draining scanner:\n%s", report)
	}
	if charged := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND (attempt_count > 0 OR skip_reason_code LIKE '%attempts_exhausted')`,
		f.asset.BlockchainID); charged != 0 {
		t.Fatalf("%d sweep items spent attempts on the scanner's back-pressure:\n%s", charged, report)
	}
	if reclaimed := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND attempt_count <> 1`,
		f.asset.BlockchainID); reclaimed != 0 {
		t.Fatalf("%d sweep legs needed more than one claim:\n%s", reclaimed, report)
	}
	if !f.payoutConfirmed(t, payout.ID) || f.scalar(t,
		`SELECT attempt_count FROM withdrawals WHERE id = ?`, payout.ID) != 1 {
		t.Fatalf("the payout did not settle on its one claim under the draining scanner:\n%s", report)
	}
	if sends := len(f.world.Sent()); sends != 4 || len(f.world.Refused()) != 0 {
		t.Fatalf("%d sends and %v refused, want the three sweep legs and the payout once each:\n%s",
			sends, f.world.Refused(), report)
	}
	if lock == "FOR NO KEY UPDATE" && f.scanner.waited() != 0 {
		t.Fatalf("readers waited behind the scanner's step:\n%s", report)
	}
	t.Logf("settled under the draining scanner:\n%s", report)
}

func (f *drainFixture) sweepsSettled(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE status = 'settled' AND ((deposit_wallet_id = ? AND chain_asset_id = ?)
		    OR (deposit_wallet_id = ? AND chain_asset_id = ?))`,
		f.nativeWallet.ID, f.asset.NativeAssetID, f.tokenWallet.ID, f.asset.TokenAssetID) == 2
}

func (f *drainFixture) payoutConfirmed(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, id) == 1
}

func (f *drainFixture) payoutReport(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var row struct {
		Status   string `gorm:"column:status"`
		Attempts int    `gorm:"column:attempt_count"`
		Error    string `gorm:"column:error"`
		Failure  string `gorm:"column:failure"`
	}
	if err := f.db.Raw(`
		SELECT status, attempt_count, COALESCE(last_error, '') AS error, COALESCE(failure_code, '') AS failure
		  FROM withdrawals WHERE id = ?`, id).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("payout %s attempts=%d last_error=%q failure=%q", row.Status, row.Attempts, row.Error, row.Failure)
}

func (f *drainFixture) sweepReport(t *testing.T) string {
	t.Helper()
	var items []struct {
		Wallet   string `gorm:"column:wallet"`
		Asset    string `gorm:"column:asset"`
		Status   string `gorm:"column:status"`
		Attempts int    `gorm:"column:attempt_count"`
		Skip     string `gorm:"column:skip"`
		Failure  string `gorm:"column:failure"`
	}
	if err := f.db.Raw(`
		SELECT CASE item.deposit_wallet_id WHEN ? THEN 'native-wallet' ELSE 'token-wallet' END AS wallet,
		       asset.standard AS asset, item.status, item.attempt_count,
		       COALESCE(item.skip_reason_code, '') AS skip, COALESCE(item.failure_code, '') AS failure
		  FROM evm_sweep_items AS item JOIN chain_assets AS asset ON asset.id = item.chain_asset_id
		 WHERE item.blockchain_id = ? ORDER BY item.created_at, item.id`,
		f.nativeWallet.ID, f.asset.BlockchainID).Scan(&items).Error; err != nil {
		t.Fatal(err)
	}
	var legs []struct {
		Kind     string `gorm:"column:kind"`
		Status   string `gorm:"column:status"`
		Attempts int    `gorm:"column:attempt_count"`
	}
	if err := f.db.Raw(`
		SELECT kind, status, attempt_count FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? ORDER BY created_at, id`, f.asset.BlockchainID).Scan(&legs).Error; err != nil {
		t.Fatal(err)
	}
	var sessions []struct {
		Status   string `gorm:"column:status"`
		Attempts int    `gorm:"column:attempt_count"`
		Failure  string `gorm:"column:failure"`
	}
	if err := f.db.Raw(`
		SELECT status, attempt_count, COALESCE(failure_code, '') AS failure FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND (attempt_count > 1 OR status <> 'planned') ORDER BY created_at, id`,
		f.asset.BlockchainID).Scan(&sessions).Error; err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, item := range items {
		lines = append(lines, fmt.Sprintf("item %s/%s %s attempts=%d skip=%q failure=%q",
			item.Wallet, item.Asset, item.Status, item.Attempts, item.Skip, item.Failure))
	}
	for _, leg := range legs {
		lines = append(lines, fmt.Sprintf("leg %s %s attempts=%d", leg.Kind, leg.Status, leg.Attempts))
	}
	for _, session := range sessions {
		lines = append(lines, fmt.Sprintf("session %s attempts=%d failure=%q", session.Status, session.Attempts,
			session.Failure))
	}
	lines = append(lines, fmt.Sprintf("node: %d sends, %d refused", len(f.world.Sent()), len(f.world.Refused())))
	return strings.Join(lines, "\n")
}
