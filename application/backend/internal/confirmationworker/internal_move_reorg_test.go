package confirmationworker

import (
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Its lane settles the move as the chain left it: confirmed, or failed on chain.
func (m *moveFixture) settle(t *testing.T, withdrawalID uuid.UUID, failed bool) {
	t.Helper()
	if failed {
		mustExec(t, m.db, `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'protocol_execution_failed',
			       failure_message = 'the transaction failed on chain',
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'confirming'`, withdrawalID)
		return
	}
	mustExec(t, m.db, `
		UPDATE withdrawals SET status = 'confirmed', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'confirming'`, withdrawalID)
}

// The scanner's rewind of the transaction's block, as the runtime role: the reversal runs before the events orphan.
func (m *moveFixture) revert(t *testing.T, transactionID uuid.UUID, position int64) {
	t.Helper()
	processor, err := NewProcessor(m.db, "internal-move-reorg-test")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, m.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_transactions
				   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
				       inclusion_block_hash = NULL, current_confirmation_count = 0,
				       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
				       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
				       scanner_stale = true, scanner_lag = NULL, reverted_at = ?, updated_at = ?
				 WHERE id = ?`, now, now, now, transactionID).Error; err != nil {
				return err
			}
			if err := processor.ReverseReorgTx(t.Context(), tx, transactionID, now); err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
				 WHERE chain_transaction_id = ?`, now, transactionID).Error; err != nil {
				return err
			}
			return tx.Exec(`UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`,
				m.blocks[position]).Error
		}); err != nil {
			t.Fatalf("rewind the move's block: %v", err)
		}
	})
}

// Included again at position with the other outcome: the chain's new events, the reorged ones left orphaned.
func (m *moveFixture) reincludeAs(
	t *testing.T, transactionID uuid.UUID, position int64, succeeded bool, effects ...treasuryEffect,
) {
	t.Helper()
	blockID := m.block(t, position)
	mustExec(t, m.db, `
		UPDATE chain_transactions
		   SET inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?, state = 'detected',
		       succeeded = ?, confirmation_calculated_at = clock_timestamp(), processed_position = NULL,
		       scanner_stale = true, scanner_lag = NULL, confirmed_at = NULL, reverted_at = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = ? + required_confirmation_count - 1, updated_at = clock_timestamp()
		 WHERE id = ?`, blockID, position, m.blockHash(position), succeeded, position, transactionID)
	eventID := uuid.New()
	mustExec(t, m.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time)
		SELECT ?, ?, ?, ?, ?, transaction.id, 'fixture:again:' || transaction.tx_hash, transaction.tx_hash,
		       'treasury_fixture_transfer', 'node', 'observed', 'provisional', 1, now()
		  FROM chain_transactions AS transaction WHERE transaction.id = ?`,
		eventID, m.blockchainID, blockID, position, m.blockHash(position), transactionID)
	for index, effect := range effects {
		kind := "balance_delta"
		if effect.fee {
			kind = "fee"
		}
		mustExec(t, m.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
				raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)`,
			uuid.New(), m.blockchainID, eventID, fmt.Sprintf("again:%d", index), index, m.assetID, effect.wallet,
			effect.address, effect.amount, effect.amount, kind)
	}
	m.atomic(t, transactionID)
}

type moveCase struct {
	Status string `gorm:"column:status"`
	Former string `gorm:"column:former_withdrawal_status"`
	Fences int64  `gorm:"column:fences"`
}

func (m *moveFixture) reorgCase(t *testing.T, withdrawalID uuid.UUID) moveCase {
	t.Helper()
	var cases []moveCase
	if err := m.db.Raw(`
		SELECT reorg.status, reorg.former_withdrawal_status,
		       (SELECT count(*) FROM outbound_canonical_reorg_account_fences AS fence WHERE fence.case_id = reorg.id)
		           AS fences
		  FROM outbound_canonical_reorg_cases AS reorg WHERE reorg.withdrawal_id = ?`, withdrawalID).
		Scan(&cases).Error; err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 {
		t.Fatalf("the move has %d reorg cases, want one", len(cases))
	}
	return cases[0]
}

// No merchant hears of an internal move, no account freezes for it, and it never reads as a withdrawal.
func (m *moveFixture) requireQuiet(t *testing.T, withdrawalID, transactionID uuid.UUID) {
	t.Helper()
	if told := m.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?`,
		withdrawalID.String()); told != 0 {
		t.Fatalf("%d events announce the internal move, want none", told)
	}
	if frozen := m.count(t, `SELECT count(*) FROM ledger_accounts WHERE blockchain_id = ? AND status <> 'active'`,
		m.blockchainID); frozen != 0 {
		t.Fatalf("%d accounts are not active after the move's reorg, want none frozen", frozen)
	}
	if withdrawal := m.count(t, `
		SELECT count(*) FROM ledger_chain_transaction_roles WHERE chain_transaction_id = ? AND role = 'withdrawal'`,
		transactionID); withdrawal != 0 {
		t.Fatal("the move's transaction reads as a withdrawal")
	}
}

// A confirmed sweep holds no principal and posted only chain effects: its reorg reverses them and opens a case alone,
// freezing nothing and telling no one (owner, 11-26); its re-inclusion posts them again and resolves the case.
func TestAReorgOfAConfirmedSweepOpensACaseAndFreezesNothing(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, tronTreasury, "tron")
	ours, treasury := m.network.ours, m.network.treasury
	m.land(t, 30, m.nextHash(), treasuryEffect{address: m.network.foreign, amount: "-10"},
		treasuryEffect{address: ours, amount: "10", wallet: &m.oursWalletID})
	m.confirm(t)
	sweep := m.sweep(t, m.db, m.assetID, "9.99", nil)
	hash, _ := m.sign(t, sweep, ours)
	m.broadcast(t, sweep, hash)
	landed := m.land(t, 40, hash,
		treasuryEffect{address: ours, amount: "-9.99", wallet: &m.oursWalletID},
		treasuryEffect{address: ours, amount: "-0.01", fee: true, wallet: &m.oursWalletID},
		treasuryEffect{address: treasury, amount: "9.99"})
	m.confirm(t)
	m.settle(t, sweep, false)

	m.revert(t, landed, 40)
	requireAmount(t, "the native balance after the reorg", m.balance(t, m.assetID), "10")
	if got := m.reorgCase(t, sweep); got != (moveCase{Status: "open", Former: "confirmed"}) {
		t.Fatalf("the sweep's reorg case = %+v, want open over its confirmed status with no fence", got)
	}
	if status, _ := m.status(t, sweep); status != "confirmed" {
		t.Fatalf("the reorged sweep is %s, want it left confirmed while its case is open", status)
	}
	m.requireQuiet(t, sweep, landed)

	m.reinclude(t, landed, 45)
	m.atomic(t, landed)
	m.confirm(t)
	requireAmount(t, "the native balance after the re-inclusion", m.balance(t, m.assetID), "9.99")
	if got := m.reorgCase(t, sweep); got != (moveCase{Status: "resolved", Former: "confirmed"}) {
		t.Fatalf("the sweep's reorg case = %+v, want resolved with no fence", got)
	}
	if status, _ := m.status(t, sweep); status != "confirmed" {
		t.Fatalf("the re-included sweep is %s, want confirmed", status)
	}
	m.requireQuiet(t, sweep, landed)
}

// EVM-32: a re-inclusion can take the other outcome in either direction. An internal move takes it as its status
// alone: no principal or rent to charge or take back, no hold to touch, no event; its effects post what the chain did.
func TestAnInternalMoveTakesItsReinclusionsOtherOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		first, again    bool
		balance, status string
	}{
		{"a confirmed sweep fails on its re-inclusion", true, false, "9.98", "failed"},
		{"a failed sweep succeeds on its re-inclusion", false, true, "9.99", "confirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			m := seedMoveNetwork(t, tronTreasury, "tron")
			ours, treasury := m.network.ours, m.network.treasury
			m.land(t, 30, m.nextHash(), treasuryEffect{address: m.network.foreign, amount: "-10"},
				treasuryEffect{address: ours, amount: "10", wallet: &m.oursWalletID})
			m.confirm(t)
			moved := []treasuryEffect{
				{address: ours, amount: "-9.99", wallet: &m.oursWalletID},
				{address: ours, amount: "-0.01", fee: true, wallet: &m.oursWalletID},
				{address: treasury, amount: "9.99"},
			}
			failedFee := []treasuryEffect{{address: ours, amount: "-0.02", fee: true, wallet: &m.oursWalletID}}
			sweep := m.sweep(t, m.db, m.assetID, "9.99", nil)
			hash, _ := m.sign(t, sweep, ours)
			m.broadcast(t, sweep, hash)
			first := moved
			if !test.first {
				first = failedFee
			}
			landed := m.landing(t, treasuryTransaction{position: 40, hash: hash, failed: !test.first, effects: first})
			m.confirm(t)
			m.settle(t, sweep, !test.first)

			m.revert(t, landed, 40)
			again := moved
			if !test.again {
				again = failedFee
			}
			m.reincludeAs(t, landed, 45, test.again, again...)
			m.confirm(t)

			requireAmount(t, "the native balance", m.balance(t, m.assetID), test.balance)
			if status, _ := m.status(t, sweep); status != test.status {
				t.Fatalf("the sweep is %s after its re-inclusion, want %s", status, test.status)
			}
			former := "confirmed"
			if !test.first {
				former = "failed"
			}
			if got := m.reorgCase(t, sweep); got != (moveCase{Status: "resolved", Former: former}) {
				t.Fatalf("the sweep's reorg case = %+v, want resolved over %s with no fence", got, former)
			}
			m.requireQuiet(t, sweep, landed)
		})
	}
}
