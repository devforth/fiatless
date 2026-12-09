package confirmationworker

import (
	"context"
	"math/big"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The hash every evmCustomers call carries.
var lateCallHash = "0x" + strings.Repeat("e1", 32)

// An operator credits amount at customer A's address, naming txHash ("" for none), where no decoded deposit
// accounts for the ether the chain holds there at block 100.
func creditGapAtA(t *testing.T, f evmCustomers, amount, txHash string) uuid.UUID {
	t.Helper()
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE id = ?`, f.depositA)
	var incident uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', 100, ?::numeric, 0, ?::numeric) RETURNING id`,
			f.blockchainID, f.depositA, f.native, amount, amount).Row().Scan(&incident); err != nil {
			t.Fatalf("open the gap: %v", err)
		}
	})
	creditAgain(t, f, incident, amount, txHash)
	return incident
}

// The console's door on an open gap, as the API server runs it.
func creditAgain(t *testing.T, f evmCustomers, incident uuid.UUID, amount, txHash string) {
	t.Helper()
	const reason = "an internal transfer the explorer shows"
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.deposit_gaps.credit', 'deposit_gap_incident', ?,
		        jsonb_strip_nulls(jsonb_build_object('expected_delta', ?::text, 'reason', ?::text,
		                                             'transaction', NULLIF(?::text, ''))), clock_timestamp())`,
		audit, incident.String(), amount, reason, txHash)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, credited, err := ops.CreditDepositGap(context.Background(), runtime, ops.CreditDepositGapRequest{
			IncidentID: incident, ExpectedDelta: amount, Reason: reason, TxHash: txHash, ConsoleAuditEventID: audit,
			Operator: "operator:console",
		}); err != nil || !credited {
			t.Fatalf("credit the gap: %v, %v", credited, err)
		}
	})
}

// A stranger's call pays the ether in wei, one internal transfer each, to the addresses given.
func (f evmCustomers) payLate(t *testing.T, to []string, wei ...string) {
	t.Helper()
	transfers := make([]chainevm.InternalTransfer, len(wei))
	for index := range wei {
		transfers[index] = chainevm.InternalTransfer{TracePath: string(rune('0' + index)), From: f.caller,
			To: strings.ToLower(to[index]), ValueAtomic: wei[index]}
	}
	f.confirm(t, f.stranger, nil, transfers)
}

// The ether A holds by the ledger: posted, net of every reversal, and the gap's status.
func (f evmCustomers) etherAtA(t *testing.T, incident uuid.UUID) string {
	t.Helper()
	var got string
	if err := f.db.Raw(`
		SELECT trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END),
		                           0))::text || ' ' || (SELECT status FROM deposit_gap_incidents WHERE id = ?)
		  FROM ledger_postings AS posting WHERE posting.chain_asset_id = ?`, incident, f.native).
		Row().Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Two readings of A at block 100, as the binary takes them a cycle apart, holding ether on chain.
func (f evmCustomers) compareA(t *testing.T, ether string) {
	t.Helper()
	held, err := ledger.ParseExactAmount(ether)
	if err != nil {
		t.Fatal(err)
	}
	read := func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				balance, _ := ledger.ExactAmountFromAtomic(new(big.Int), 0)
				if asset.Native {
					balance = held
				}
				readings = append(readings, depositrecon.Reading{DepositWalletID: wallet.DepositWalletID,
					ChainAssetID: asset.ID, From: 100, To: 100, Balance: balance})
			}
		}
		return readings, nil
	}
	for _, age := range []string{"1 day", "2 minutes"} {
		mustExec(t, f.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, age)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := depositrecon.Run(context.Background(), runtime, f.blockchainID, read); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
		})
	}
}

// C-08: an operator credited the gap with T's hash, then a fixed decoder recorded T: both counted, and the double credit
// could be spent until an engineer reversed it. The credit is reversed as T posts, in its transaction.
func TestAGapCreditItsLateChainEffectRepeatsIsReversedBesideIt(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	// The operator's spelling: upper case, no 0x.
	incident := creditGapAtA(t, f, "1.5", strings.ToUpper(lateCallHash[2:]))
	f.payLate(t, []string{f.customerA}, "1500000000000000000")
	if got := f.etherAtA(t, incident); got != "1.5 superseded" {
		t.Fatalf("the ledger holds %s at A, want the one credit of 1.5 with the gap superseded", got)
	}
	var reversal string
	if err := f.db.Raw(`
		SELECT reversal.source_type || ' ' || reversal.direction || ' ' || trim_scale(reversal.amount)::text || ' ' ||
		       audit.action || ' ' || audit.actor_type
		  FROM deposit_gap_incidents AS gap
		  JOIN ledger_postings AS reversal
		    ON reversal.id = gap.reversal_posting_id AND reversal.reverses_posting_id = gap.posting_id
		  JOIN audit_events AS audit ON audit.id = reversal.audit_event_id
		 WHERE gap.id = ?`, incident).Row().Scan(&reversal); err != nil ||
		reversal != "reversal debit 1.5 deposit_gap.superseded worker" {
		t.Fatalf("the gap's reversal is %q (%v), want the worker's audited reversal of its credit", reversal, err)
	}
	var repeated uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, lateCallHash).Row().
		Scan(&repeated); err != nil {
		t.Fatal(err)
	}
	testutil.CreditReversedOnce(t, f.db, incident, depositrecon.ReversedByChainEffect, &repeated)
	f.compareA(t, "1.5")
	var compared int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_readings
		WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND compared_at IS NOT NULL`, f.depositA, f.native).
		Row().Scan(&compared); err != nil || compared != 1 {
		t.Fatalf("%d compared readings of A's ether (%v): the comparison never ran", compared, err)
	}
	var incidents []string
	if err := f.db.Raw(`SELECT kind || ' ' || status FROM deposit_gap_incidents ORDER BY detected_at`).
		Scan(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(incidents, ", ") != "deposit_gap superseded" {
		t.Fatalf("after the comparison the incidents are %q, want the superseded gap alone", incidents)
	}
}

// Two credits naming one movement: the movement repeats one of them, the first, and the other stays credited.
func TestALateEffectSupersedesOneCreditOfItsMovement(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	first := creditGapAtA(t, f, "1.5", lateCallHash)
	// The chain held 1.5 more at the next comparison, and the operator named the same transaction again.
	var second uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', 100, 3, 1.5, 1.5) RETURNING id`,
			f.blockchainID, f.depositA, f.native).Row().Scan(&second); err != nil {
			t.Fatalf("open the second gap: %v", err)
		}
	})
	creditAgain(t, f, second, "1.5", lateCallHash)
	f.payLate(t, []string{f.customerA}, "1500000000000000000")
	if got := f.etherAtA(t, first) + " / " + f.etherAtA(t, second); got != "3 superseded / 3 credited" {
		t.Fatalf("the ledger and the gaps read %s, want the first credit superseded and the second kept", got)
	}
	var reversals []string
	if err := f.db.Raw(`SELECT payload->>'credit_id' FROM outbox_events WHERE event_type = ?`,
		depositrecon.CreditReversedEvent).Scan(&reversals).Error; err != nil ||
		len(reversals) != 1 || reversals[0] != first.String() {
		t.Fatalf("reversal events name the credits %v (%v), want the first alone", reversals, err)
	}
}

// What the credit names must be the movement: anything less stays credited, for the operator's door.
func TestAGapCreditStaysWhereTheLateEffectIsAnotherMovement(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		hash string
		to   func(f evmCustomers) []string
		wei  []string
		want string
	}{
		"no hash":         {"", func(f evmCustomers) []string { return []string{f.customerA} }, []string{"1500000000000000000"}, "3 credited"},
		"another amount":  {lateCallHash, func(f evmCustomers) []string { return []string{f.customerA} }, []string{"1000000000000000000"}, "2.5 credited"},
		"another wallet":  {lateCallHash, func(f evmCustomers) []string { return []string{f.customerB} }, []string{"1500000000000000000"}, "3 credited"},
		"another hash":    {"0x" + strings.Repeat("e2", 32), func(f evmCustomers) []string { return []string{f.customerA} }, []string{"1500000000000000000"}, "3 credited"},
		"two transfers":   {lateCallHash, func(f evmCustomers) []string { return []string{f.customerA, f.customerA} }, []string{"1000000000000000000", "500000000000000000"}, "1.5 superseded"},
		"part of the gap": {lateCallHash, func(f evmCustomers) []string { return []string{f.customerA, f.customerB} }, []string{"1000000000000000000", "500000000000000000"}, "3 credited"},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			incident := creditGapAtA(t, f, "1.5", tc.hash)
			f.payLate(t, tc.to(f), tc.wei...)
			if got := f.etherAtA(t, incident); got != tc.want {
				t.Fatalf("the ledger holds %s, want %s", got, tc.want)
			}
		})
	}
}

// The movement counts once it posts: a transaction confirmed before it is the ledger's posts nothing, so the credit stays
// the only count until its link arrives and the late work posts the movement, the reversal beside it.
func TestAGapCreditIsReversedOnlyAsItsMovementPosts(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	incident := creditGapAtA(t, f, "1.5", lateCallHash)
	transaction := f.call(t, "0x"+strings.Repeat("ab", 32), f.stranger, nil, []chainevm.InternalTransfer{{
		TracePath: "0", From: f.caller, To: strings.ToLower(f.customerA), ValueAtomic: "1500000000000000000"}})
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	// Not yet the ledger's: its link arrives late.
	for _, table := range []string{"ledger_chain_transaction_roles"} {
		testutil.WithTriggersDisabled(t, f.db, table, func(tx *gorm.DB) {
			mustExec(t, tx, `DELETE FROM `+table+` WHERE chain_transaction_id = ?`, transactionID)
		})
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)`,
			f.blockchainID, chainevm.Stream, transaction.Block.Position+1, transaction.Block.ID, transaction.Block.Hash,
			transaction.Block.Position, transaction.Block.Hash)
		processor, err := NewProcessor(runtime, "late-offset-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
			t.Fatalf("confirm the transaction: %v", err)
		}
	})
	if got := f.etherAtA(t, incident); got != "1.5 credited" {
		t.Fatalf("before its link the ledger holds %s, want the credit alone", got)
	}
	linkTransactionToLedger(t, lateLinkFixture{db: f.db, blockchainID: f.blockchainID, transactionID: transactionID})
	var confirmed models.ChainTransaction
	if err := f.db.First(&confirmed, "id = ?", transactionID).Error; err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "late-offset-test")
		if err != nil {
			t.Fatal(err)
		}
		// As the late work materialises a transaction whose link arrived.
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			return processor.materializeConfirmedEffects(t.Context(), tx, &confirmed, now)
		}); err != nil {
			t.Fatalf("the late materialization: %v", err)
		}
	})
	if got := f.etherAtA(t, incident); got != "1.5 superseded" {
		t.Fatalf("after its link the ledger holds %s, want the movement alone", got)
	}
}
