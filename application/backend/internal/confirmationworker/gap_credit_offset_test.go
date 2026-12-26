package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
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

// Customer A's address holds chain at block 100, where the ledger counts counted.
func openGapAtA(t *testing.T, f evmCustomers, chain, counted string) uuid.UUID {
	t.Helper()
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE id = ?`, f.depositA)
	var incident uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', 100, ?::numeric, ?::numeric, ?::numeric - ?::numeric) RETURNING id`,
			f.blockchainID, f.depositA, f.native, chain, counted, chain, counted).Row().Scan(&incident); err != nil {
			t.Fatalf("open the gap: %v", err)
		}
	})
	return incident
}

// An operator credits that gap, naming txHash ("" for none).
func creditGapAtA(t *testing.T, f evmCustomers, amount, txHash string) uuid.UUID {
	t.Helper()
	incident := openGapAtA(t, f, amount, "0")
	creditAgain(t, f, incident, amount, txHash)
	return incident
}

// What the console sends for a credit of the gap, its audit row written.
func gapCreditRequest(t *testing.T, f evmCustomers, incident uuid.UUID, amount, txHash string) ops.CreditDepositGapRequest {
	t.Helper()
	const reason = "an internal transfer the explorer shows"
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.deposit_gaps.credit', 'deposit_gap_incident', ?,
		        jsonb_build_object('expected_delta', ?::text, 'reason', ?::text, 'transaction', NULLIF(?::text, '')), clock_timestamp())`,
		audit, incident.String(), amount, reason, txHash)
	return ops.CreditDepositGapRequest{IncidentID: incident, ExpectedDelta: amount, Reason: reason, TxHash: txHash,
		ConsoleAuditEventID: audit, Operator: "operator:console"}
}

// The console's door on an open gap, as the API server runs it.
func creditAgain(t *testing.T, f evmCustomers, incident uuid.UUID, amount, txHash string) {
	t.Helper()
	request := gapCreditRequest(t, f, incident, amount, txHash)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, credited, err := ops.CreditDepositGap(context.Background(), runtime, request); err != nil || !credited {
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
	f.compareAssetAtA(t, f.native, ether)
}

// As compareA, holding amount of that asset alone.
func (f evmCustomers) compareAssetAtA(t *testing.T, held uuid.UUID, amount string) {
	t.Helper()
	exact, err := ledger.ParseExactAmount(amount)
	if err != nil {
		t.Fatal(err)
	}
	read := func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				balance, _ := ledger.ExactAmountFromAtomic(new(big.Int), 0)
				if asset.ID == held {
					balance = exact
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

// An operator credited the gap with T's hash, then a fixed decoder recorded T: both counted, and the double credit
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
	second := openGapAtA(t, f, "3", "1.5")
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

// The payment a gap misses is recorded and posted, not yet committed, as the operator credits the gap: the door waits
// for the posting's account before it reads the ledger, then refuses, or the payment would count twice. The account may
// be the posting's own row, which no lock of a row finds yet.
func TestAGapCreditWaitsForThePostingOfItsPayment(t *testing.T) {
	t.Parallel()
	for name, seen := range map[string]bool{"the asset's first posting": false, "an asset posted before": true} {
		t.Run(name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			incident := openGapAtA(t, f, "1.5", "0")
			request := gapCreditRequest(t, f, incident, "1.5", lateCallHash)
			if seen {
				mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id)
					VALUES (gen_random_uuid(), ?, ?)`, f.blockchainID, f.native)
			}
			payment := f.call(t, "0x"+strings.Repeat("ab", 32), f.stranger, nil, []chainevm.InternalTransfer{{
				TracePath: "0", From: f.caller, To: strings.ToLower(f.customerA), ValueAtomic: "1500000000000000000"}})
			f.liveCheckpoint(t, *payment.Block.ID, payment.Block.Hash)

			held := f.db.Begin()
			defer held.Rollback()
			writer, err := canonical.NewWriter(held, f.addressMode())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(t.Context(), canonical.Batch{
				BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
				Provider: "gap-credit-test", Status: models.ChainEventStatusCanonical,
				Finality: models.ChainFinalityProvisional, Transactions: []canonical.Transaction{payment},
			}); err != nil {
				t.Fatalf("write the payment: %v", err)
			}
			worker, err := NewProcessor(held, "gap-credit-test")
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
				t.Fatalf("post the payment: %v", err)
			}

			answered := make(chan error, 1)
			go func() {
				_, _, err := ops.CreditDepositGap(context.Background(), f.db, request)
				answered <- err
			}()
			waitForLockWait(t, f.db)
			if err := held.Commit().Error; err != nil {
				t.Fatal(err)
			}
			var refusal *ops.DepositGapRefusal
			if err := <-answered; !errors.As(err, &refusal) || refusal.Code != ops.DepositGapChanged {
				t.Errorf("the credit beside its payment's posting = %v, want the %s refusal", err, ops.DepositGapChanged)
			}
			if got := f.etherAtA(t, incident); got != "1.5 open" {
				t.Fatalf("the ledger holds %s for a payment of 1.5, want it once and the gap open", got)
			}
		})
	}
}

// The one open incident of that kind.
func (f evmCustomers) openIncident(t *testing.T, kind string) (id uuid.UUID, delta string) {
	t.Helper()
	if err := f.db.Raw(`SELECT id, trim_scale(delta)::text FROM deposit_gap_incidents
		WHERE kind = ? AND status = 'open'`, kind).Row().Scan(&id, &delta); err != nil {
		t.Fatalf("no open %s: %v", kind, err)
	}
	return id, delta
}

func (f evmCustomers) reverseCredit(t *testing.T, alarm, credit uuid.UUID, amount string) (ops.ReversedGapCredit, error) {
	t.Helper()
	var done ops.ReversedGapCredit
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		done, _, err = ops.ReverseGapCredit(context.Background(), runtime, ops.ReverseGapCreditRequest{IncidentID: alarm,
			CreditID: credit, Amount: amount, Operator: "alice", Reason: "the walk recorded one of the payments"})
	})
	return done, err
}

// One gap of 5.5 is two payments, credited whole; the ledger then records the 1.5. The credit comes back whole, and what
// is still missing opens a gap of its own.
func TestACreditTheLedgerRecordedInPartIsTakenBackWhole(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	credit := creditGapAtA(t, f, "5.5", lateCallHash)
	f.payLate(t, []string{f.customerA}, "1500000000000000000")
	f.compareA(t, "5.5")
	alarm, excess := f.openIncident(t, "ledger_above_chain")
	if excess != "-1.5" {
		t.Fatalf("the alarm stands at %s, want -1.5", excess)
	}
	done, err := f.reverseCredit(t, alarm, credit, "1.5")
	if err != nil || done.Amount != "5.5" {
		t.Fatalf("reverse = %+v, %v; want the credit's own 5.5 taken back", done, err)
	}
	var audited string
	if err := f.db.Raw(`SELECT metadata ->> 'amount' FROM audit_events WHERE id = ?`, done.AuditEventID).
		Row().Scan(&audited); err != nil || audited != "5.5" {
		t.Fatalf("the audit names %q (%v), want the credit's own 5.5", audited, err)
	}
	f.compareA(t, "5.5")
	rest, missing := f.openIncident(t, "deposit_gap")
	if missing != "4" {
		t.Fatalf("the next comparison opens a gap of %s, want the 4 nothing recorded", missing)
	}
	creditAgain(t, f, rest, missing, "")
	if got := f.etherAtA(t, rest); got != "5.5 credited" {
		t.Fatalf("the ledger holds %s for payments of 5.5", got)
	}

	// The same of the second credit, of whose 4 a walk records 1; the first came back before it was made.
	f.walkFinds(t, 1, "1")
	f.compareA(t, "5.5")
	alarm, excess = f.openIncident(t, "ledger_above_chain")
	if _, err := f.reverseCredit(t, alarm, rest, "1"); err != nil {
		t.Fatalf("reverse the second credit under an alarm of %s: %v", excess, err)
	}
	if got := f.etherAtA(t, rest); got != "2.5 superseded" {
		t.Fatalf("the ledger holds %s, want the 2.5 it recorded", got)
	}
}

// The same over a reorg: the payment the walk finds again posts on its old chain of reversals, not as a new posting.
func TestACreditAWalkRecordedInPartIsTakenBackWhole(t *testing.T) {
	t.Parallel()
	f, credit, payment := missedByTheScanner(t, "5")
	creditAgain(t, f, credit, "5", fencedTxHash)
	if err := f.historyWalk(t, 1, payment(fencedNew)); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	f.compareA(t, "5")
	alarm, _ := f.openIncident(t, "ledger_above_chain")
	if done, err := f.reverseCredit(t, alarm, credit, "1"); err != nil || done.Amount != "5" {
		t.Fatalf("reverse = %+v, %v; want the credit's own 5 taken back", done, err)
	}
	if got := f.etherAtA(t, credit); got != "1 superseded" {
		t.Fatalf("the ledger holds %s, want the payment the walk found alone", got)
	}
}

// Two gaps credited one by one, both payments recorded before anybody reversed the first: the alarm is their sum, and
// each credit comes back by itself.
func TestTwoCreditsTheLedgerRecordedTogetherAreTakenBackOneByOne(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	first := creditGapAtA(t, f, "1.5", "")
	second := openGapAtA(t, f, "4", "1.5")
	creditAgain(t, f, second, "2.5", "")
	f.payLate(t, []string{f.customerA, f.customerA}, "1500000000000000000", "2500000000000000000")
	for _, step := range []struct {
		credit                 uuid.UUID
		excess, amount, ledger string
	}{{first, "-4", "4", "6.5 superseded"}, {second, "-2.5", "2.5", "4 superseded"}} {
		f.compareA(t, "4")
		alarm, excess := f.openIncident(t, "ledger_above_chain")
		if excess != step.excess {
			t.Fatalf("the alarm stands at %s, want %s", excess, step.excess)
		}
		if _, err := f.reverseCredit(t, alarm, step.credit, step.amount); err != nil {
			t.Fatalf("reverse a credit under an alarm of %s: %v", excess, err)
		}
		if got := f.etherAtA(t, step.credit); got != step.ledger {
			t.Fatalf("the ledger holds %s, want %s", got, step.ledger)
		}
	}
}

// Credits of 5.5 at block 90 and of 3 at block 100, each recorded in part since, 3.5 and 2.5: both come back, the older
// under an alarm of the amount already taken back.
func TestTwoCreditsRecordedInPartAreBothTakenBack(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	older := openGapAtA(t, f, "5.5", "0")
	mustExec(t, f.db, `UPDATE deposit_gap_incidents SET position = 90 WHERE id = ?`, older)
	creditAgain(t, f, older, "5.5", "")
	newer := openGapAtA(t, f, "8.5", "5.5")
	creditAgain(t, f, newer, "3", "")
	f.payLate(t, []string{f.customerA}, "2500000000000000000")
	f.walkFinds(t, 1, "3.5")
	if _, err := f.reverseCredit(t, f.alarmAt(t, "8.5", "6"), newer, "6"); err != nil {
		t.Fatalf("reverse the newer credit: %v", err)
	}
	if _, err := f.reverseCredit(t, f.alarmAt(t, "8.5", "3"), older, "3"); err != nil {
		t.Fatalf("reverse the older credit after it: %v", err)
	}
	if got := f.etherAtA(t, older); got != "6 superseded" {
		t.Fatalf("the ledger holds %s, want the 6 it recorded", got)
	}
}

// One of two credits is exactly the payment recorded since, so the other is right: the door names the one.
func TestTheDoorNamesTheCreditThatIsTheAlarm(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	repeated := creditGapAtA(t, f, "1.5", "")
	right := openGapAtA(t, f, "4", "1.5")
	creditAgain(t, f, right, "2.5", "")
	f.payLate(t, []string{f.customerA}, "1500000000000000000")
	f.compareA(t, "4")
	alarm, _ := f.openIncident(t, "ledger_above_chain")
	f.refusesReversal(t, alarm, right, "1.5", "the credit of deposit gap "+repeated.String()+" is exactly the 1.5")
	if _, err := f.reverseCredit(t, alarm, repeated, "1.5"); err != nil {
		t.Fatalf("reverse the credit the door named: %v", err)
	}
}

func (f evmCustomers) refusesReversal(t *testing.T, alarm, credit uuid.UUID, amount, says string) {
	t.Helper()
	_, err := f.reverseCredit(t, alarm, credit, amount)
	var refusal *ops.DepositGapRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.GapCreditOtherAmount || !strings.Contains(refusal.Message, says) {
		t.Fatalf("reverse = %v, want the %s refusal saying %q", err, ops.GapCreditOtherAmount, says)
	}
}

// A credit that is not the alarm's amount stays when the payments the ledger took in since do not explain the alarm:
// money may have left the address.
func TestACreditThatPaymentsSinceDoNotExplainIsNotTakenBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ held, amount, says, table, statement string }{
		"a payment smaller than the alarm": {held: "5", amount: "2", says: "took in only 1.5 at"},
		"the payment posted before the credit": {"5.5", "1.5", "took in only 0 at", "ledger_postings", `UPDATE ledger_postings
			SET created_at = created_at - interval '1 day' WHERE chain_effect_id IS NOT NULL`},
		"the payment is above the credit's block": {"5.5", "1.5", "took in only 0 at", "deposit_gap_incidents",
			`UPDATE deposit_gap_incidents SET position = 99 WHERE status = 'credited'`},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			credit := creditGapAtA(t, f, "5.5", "")
			f.payLate(t, []string{f.customerA}, "1500000000000000000")
			f.compareA(t, tc.held)
			if tc.table != "" {
				testutil.WithTriggersDisabled(t, f.db, tc.table, func(tx *gorm.DB) { mustExec(t, tx, tc.statement) })
			}
			alarm, _ := f.openIncident(t, "ledger_above_chain")
			f.refusesReversal(t, alarm, credit, tc.amount, tc.says)
		})
	}
	// The ledger counted the payment when the credit was made; a reorg took it and gave it back since, at another log
	// index of the new block: another posting, of the same transaction.
	t.Run("a transfer that came back at another log index", func(t *testing.T) {
		f := seedEVMCustomersOn(t, "97")
		oldID := f.liveBlock(t, fencedOld, "canonical")
		f.scanned(t, oldID, f.tokenPayment(fencedOld, rereadFee, 5_000_000))
		mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
			WHERE id = ?`, f.depositA)
		f.compareAssetAtA(t, f.token, "7")
		credit, _ := f.openIncident(t, "deposit_gap")
		creditAgain(t, f, credit, "2", "")
		f.rewindBlock100(t, oldID, fencedOld)
		shifted := f.tokenPayment(fencedNew, rereadFee, 5_000_000)
		shifted.Logs[0].LogIndex = 4
		f.scanned(t, f.liveBlock(t, fencedNew, "canonical"), shifted)
		f.compareAssetAtA(t, f.token, "6.5")
		alarm, _ := f.openIncident(t, "ledger_above_chain")
		f.refusesReversal(t, alarm, credit, "0.5", "took in only 0 at")
	})
}

// The newest credit made the ledger and the chain equal, so only what came in since explains an alarm: a payment that
// credit, or a reversal, already settled does not, and no reversal takes a loss out of the alarm.
func TestAReversalHidesNoLossBesideACredit(t *testing.T) {
	t.Parallel()
	t.Run("payments already settled", func(t *testing.T) {
		t.Parallel()
		f := seedWatchedA(t)
		older := f.creditGapOf(t, "5.5")
		f.walkFinds(t, 1, "1.5")
		// 5 more came unseen: the gap is what is left of it beside the 1.5 counted twice.
		newest := f.creditGapOf(t, "10.5")
		alarm := f.alarmAt(t, "9.5", "1")
		f.refusesReversal(t, alarm, older, "1", "took in only 0 at")
		f.refusesReversal(t, alarm, newest, "1", "took in only 0 at")
		f.walkFinds(t, 2, "5")
		if _, err := f.reverseCredit(t, f.alarmAt(t, "10.5", "5"), newest, "5"); err != nil {
			t.Fatalf("reverse the newest credit: %v", err)
		}
		f.refusesReversal(t, f.alarmAt(t, "9.5", "2.5"), older, "2.5", "took in only 1.5 at")
	})
	t.Run("a spend found beside the payment", func(t *testing.T) {
		t.Parallel()
		f := seedWatchedA(t)
		credit := f.creditGapOf(t, "5")
		f.walkFinds(t, 1, "1.5")
		f.walkFinds(t, 2, "-0.5")
		f.refusesReversal(t, f.alarmAt(t, "4.5", "1.5"), credit, "1.5", "took in only 1 at")
		if _, err := f.reverseCredit(t, f.alarmAt(t, "5", "1"), credit, "1"); err != nil {
			t.Fatalf("reverse the credit with nothing lost: %v", err)
		}
	})
	t.Run("the credit is no more than came in", func(t *testing.T) {
		t.Parallel()
		f := seedWatchedA(t)
		credit := f.creditGapOf(t, "1.5")
		f.walkFinds(t, 1, "1.5")
		if _, err := f.reverseCredit(t, f.alarmAt(t, "1", "2"), credit, "2"); err != nil {
			t.Fatalf("reverse the credit beside a loss: %v", err)
		}
		f.alarmAt(t, "1", "0.5")
	})
	t.Run("nothing came in since, and another credit is what left", func(t *testing.T) {
		t.Parallel()
		f := seedWatchedA(t)
		credit := f.creditGapOf(t, "5.5")
		f.creditGapOf(t, "7")
		f.refusesReversal(t, f.alarmAt(t, "5.5", "1.5"), credit, "1.5", "money may have left the address")
	})
}

// Customer A's history is walked, and the scanner stands at block 100.
func seedWatchedA(t *testing.T) evmCustomers {
	t.Helper()
	f := seedEVMCustomersOn(t, "97")
	block := "0x" + strings.Repeat("ab", 32)
	f.liveCheckpoint(t, f.liveBlock(t, block, "canonical"), block)
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE id = ?`, f.depositA)
	return f
}

// The gap a comparison opens where the chain holds that ether, credited by an operator who names no transaction.
func (f evmCustomers) creditGapOf(t *testing.T, held string) uuid.UUID {
	t.Helper()
	f.compareA(t, held)
	gap, missing := f.openIncident(t, "deposit_gap")
	creditAgain(t, f, gap, missing, "")
	return gap
}

// The alarm a comparison leaves open where the chain holds that ether, counting excess above it.
func (f evmCustomers) alarmAt(t *testing.T, held, excess string) uuid.UUID {
	t.Helper()
	f.compareA(t, held)
	alarm, delta := f.openIncident(t, "ledger_above_chain")
	if delta != "-"+excess {
		t.Fatalf("the alarm stands at %s, want %s above the chain", delta, excess)
	}
	return alarm
}

// A walk finds one more transaction at block 100 that pays A that ether, or spends it with a minus.
func (f evmCustomers) walkFinds(t *testing.T, generation int64, ether string) {
	t.Helper()
	exact, err := ledger.ParseExactAmount(strings.TrimPrefix(ether, "-") + "e18")
	if err != nil {
		t.Fatal(err)
	}
	from, to := f.caller, strings.ToLower(f.customerA)
	if strings.HasPrefix(ether, "-") {
		from, to = to, f.stranger
	}
	found := f.rereadObservation("0x"+strings.Repeat("ab", 32), rereadFee)
	found.TxHash = "0x" + strings.Repeat(fmt.Sprintf("%02x", generation), 32)
	found.To, found.ValueAtomic, found.Logs = new(f.caller), "0", nil
	found.InternalTransfers = []chainevm.InternalTransfer{{TracePath: "0", From: from, To: to, ValueAtomic: exact.String()}}
	if err := f.historyWalk(t, generation, found); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
}
