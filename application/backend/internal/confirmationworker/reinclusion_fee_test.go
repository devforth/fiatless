package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What the ledger charged for the payout: its settlement roots, its transaction's effect postings, and every
// reversal chained below them.
func payoutCharged(t *testing.T, db *gorm.DB, withdrawalID, transactionID uuid.UUID) string {
	t.Helper()
	var charged string
	if err := db.Raw(`
		WITH RECURSIVE roots AS (
		    SELECT posting.id FROM ledger_postings posting
		     WHERE posting.withdrawal_id = ? AND posting.source_type = 'withdrawal_settlement'
		    UNION ALL
		    SELECT posting.id FROM ledger_postings posting
		      JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		      JOIN chain_events event ON event.id = effect.event_id
		     WHERE event.chain_transaction_id = ?
		), chain AS (
		    SELECT posting.id, posting.direction, posting.amount
		      FROM ledger_postings posting JOIN roots ON roots.id = posting.id
		    UNION ALL
		    SELECT child.id, child.direction, child.amount
		      FROM ledger_postings child JOIN chain ON child.reverses_posting_id = chain.id
		)
		SELECT COALESCE(trim_scale(sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END)), 0)::text
		  FROM chain`, withdrawalID, transactionID).Scan(&charged).Error; err != nil {
		t.Fatal(err)
	}
	return charged
}

// The observation at a new canonical block, through the real EVM decoder.
func (f evmCustomers) observedAt(
	t *testing.T, position int64, blockHash string, observation chainevm.Observation,
) canonical.Transaction {
	t.Helper()
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("cd", 32))
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	observation.BlockHash, observation.BlockNumber = blockHash, uint64(position)
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The ledger in asset: credits less debits.
func (f evmCustomers) ledger(t *testing.T, asset uuid.UUID) string {
	t.Helper()
	var net string
	if err := f.db.Raw(`
		SELECT COALESCE(trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)), 0)::text
		  FROM ledger_postings WHERE chain_asset_id = ?`, asset).Scan(&net).Error; err != nil {
		t.Fatal(err)
	}
	return net
}

// The scanner's write as the runtime role; returns what the writer refused.
func (f evmCustomers) write(t *testing.T, transaction canonical.Transaction) error {
	t.Helper()
	var writeErr error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, f.addressMode())
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr = writer.Write(t.Context(), canonical.Batch{
			BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "own-spend:test", Status: models.ChainEventStatusCanonical,
			Finality:     models.ChainFinalityProvisional,
			Transactions: []canonical.Transaction{transaction},
		})
	})
	return writeErr
}

// A stranger's EIP-1559 deposit is reorganised out and re-included a block later, where the base fee (so the
// effective gas price, so the fee) differs: it is written without a conflict and credits the customer again.
func TestAReincludedDepositAtAnotherFeeIsCreditedAgain(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	deposit := func(position int64, blockHash, fee string) canonical.Transaction {
		to := strings.ToLower(f.customerA)
		return f.observedAt(t, position, blockHash, chainevm.Observation{
			TxHash: "0x" + strings.Repeat("d7", 32), From: f.stranger, To: &to,
			ValueAtomic: "1000000000000000000", FeeAtomic: fee, Input: "0x", Succeeded: true,
		})
	}
	first := "0x" + strings.Repeat("a1", 32)
	// 21000 gas at a 1 gwei effective price.
	transactionID, _ := confirmAndName(t, f.db, f.blockchainID, chainevm.Stream,
		deposit(100, first, "21000000000000"), f.addressMode())
	f.reorg(t, transactionID, first)
	if credited := f.ledger(t, f.native); credited != "0" {
		t.Fatalf("premise: the reorg left the ledger at %s, want 0", credited)
	}

	// Re-included one block later at 1.25 gwei.
	again := deposit(101, "0x"+strings.Repeat("a2", 32), "26250000000000")
	writeAsScanner(t, f.db, f.blockchainID, again, f.addressMode())
	named := confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, again.Block)

	confirmed := named["transaction.confirmed"]
	if len(confirmed) != 1 || confirmed[0].ExternalID != "customer-a1" || confirmed[0].Amount != "1" {
		t.Fatalf("the re-confirmation named %+v, want customer-a1's 1", confirmed)
	}
	if credited := f.ledger(t, f.native); credited != "1" {
		t.Fatalf("the ledger after the re-inclusion reads %s, want the 1 deposited", credited)
	}
	var rawFee string
	if err := f.db.Raw(`SELECT raw_fee FROM chain_transactions WHERE id = ?`, transactionID).Scan(&rawFee).Error; err != nil {
		t.Fatal(err)
	}
	if rawFee != "26250000000000" {
		t.Fatalf("stored raw fee = %s, want the re-inclusion's", rawFee)
	}
}

// A reorg moves a token deposit from block A to block B and back: it is credited once at each, at that block's amount,
// and B's events are replaced by A's again when they differ.
func TestADepositReorganisedThereAndBackIsCreditedOnce(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, fee string
		atomic    int64
		credited  string
		retired   int64
	}{
		{"the same at B", "21000000000000", 10_000_000, "10", 0},
		{"another amount and fee at B", "26250000000000", 25_000_000, "25", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			hashA, hashB := "0x"+strings.Repeat("a1", 32), "0x"+strings.Repeat("a2", 32)
			deposit := func(blockHash, fee string, atomic int64) canonical.Transaction {
				contract := f.contract
				return f.observedAt(t, 100, blockHash, chainevm.Observation{
					TxHash: "0x" + strings.Repeat("da", 32), From: f.stranger, To: &contract,
					ValueAtomic: "0", FeeAtomic: fee, Input: "0x", Succeeded: true,
					Logs: []chainevm.LogObservation{
						erc20TransferLog(3, f.contract, f.stranger, f.customerA, atomic)},
				})
			}
			credited := func(at string, want string) {
				t.Helper()
				if got := f.ledger(t, f.token); got != want {
					t.Fatalf("the token ledger %s reads %s, want %s", at, got, want)
				}
			}
			atA := deposit(hashA, "21000000000000", 10_000_000)
			transactionID, _ := confirmAndName(t, f.db, f.blockchainID, chainevm.Stream, atA, f.addressMode())
			credited("at A", "10")
			f.reorg(t, transactionID, hashA)
			credited("after A left", "0")

			atB := deposit(hashB, test.fee, test.atomic)
			writeAsScanner(t, f.db, f.blockchainID, atB, f.addressMode())
			confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, atB.Block)
			credited("at B", test.credited)
			f.reorg(t, transactionID, hashB)
			credited("after B left", "0")

			mustExec(t, f.db, `UPDATE chain_blocks SET status = 'canonical' WHERE blockchain_id = ? AND block_hash = ?`,
				f.blockchainID, hashA)
			writeAsScanner(t, f.db, f.blockchainID, atA, f.addressMode())
			named := confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, atA.Block)
			credited("back at A", "10")
			if confirmed := named["transaction.confirmed"]; len(confirmed) != 1 || confirmed[0].Amount != "10" {
				t.Fatalf("back at A, transaction.confirmed names %+v, want customer-a1's 10", confirmed)
			}
			var events struct{ Live, Retired int64 }
			if err := f.db.Raw(`
				SELECT count(*) FILTER (WHERE event.status = 'canonical' AND event.block_hash = ?
				                          AND effect.raw_amount = '10000000') AS live,
				       count(*) FILTER (WHERE event.status = 'orphaned' AND event.event_key LIKE '%#superseded:%') AS retired
				  FROM chain_events AS event JOIN chain_effects AS effect ON effect.event_id = event.id
				 WHERE event.chain_transaction_id = ? AND effect.chain_asset_id = ? AND effect.amount > 0`,
				hashA, transactionID, f.token).Scan(&events).Error; err != nil {
				t.Fatal(err)
			}
			if events.Live != 1 || events.Retired != test.retired {
				t.Fatalf("back at A, the transfer has %+v, want 1 live and %d retired", events, test.retired)
			}
		})
	}
}

// Our deposit wallet pays the fee: the reorg reverses the first fee exactly and the re-inclusion posts its own.
func TestAnOwnSpendReincludedAtAnotherFeePostsTheNewFee(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	customer := strings.ToLower(f.customerA)
	confirmAndName(t, f.db, f.blockchainID, chainevm.Stream,
		f.observedAt(t, 90, "0x"+strings.Repeat("90", 32), chainevm.Observation{
			TxHash: "0x" + strings.Repeat("d6", 32), From: f.stranger, To: &customer,
			ValueAtomic: "1000000000000000000", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		}), f.addressMode())
	spend := func(position int64, blockHash, fee string) canonical.Transaction {
		to := f.stranger
		return f.observedAt(t, position, blockHash, chainevm.Observation{
			TxHash: "0x" + strings.Repeat("d8", 32), From: f.customerA, To: &to,
			ValueAtomic: "500000000000000000", FeeAtomic: fee, Input: "0x", Succeeded: true,
		})
	}
	first := "0x" + strings.Repeat("b1", 32)
	transactionID, _ := confirmAndName(t, f.db, f.blockchainID, chainevm.Stream,
		spend(100, first, "21000000000000"), f.addressMode())
	if net := f.ledger(t, f.native); net != "0.499979" {
		t.Fatalf("premise: after the spend the ledger reads %s, want 1 - 0.5 - 0.000021", net)
	}
	f.reorg(t, transactionID, first)

	again := spend(101, "0x"+strings.Repeat("b2", 32), "26250000000000")
	writeAsScanner(t, f.db, f.blockchainID, again, f.addressMode())
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, again.Block)

	if net := f.ledger(t, f.native); net != "0.49997375" {
		t.Fatalf("after the re-inclusion the ledger reads %s, want 1 - 0.5 - 0.00002625", net)
	}
	var fees []struct {
		Amount   string `gorm:"column:amount"`
		Reversed bool   `gorm:"column:reversed"`
	}
	if err := f.db.Raw(`
		SELECT trim_scale(root.amount)::text AS amount,
		       EXISTS (SELECT 1 FROM ledger_postings reversal WHERE reversal.reverses_posting_id = root.id) AS reversed
		  FROM ledger_postings root
		  JOIN chain_effects effect ON effect.id = root.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND root.role = 'network_fee'
		 ORDER BY root.created_at, root.id`, transactionID).Scan(&fees).Error; err != nil {
		t.Fatal(err)
	}
	if len(fees) != 2 || fees[0].Amount != "0.000021" || !fees[0].Reversed ||
		fees[1].Amount != "0.00002625" || fees[1].Reversed {
		t.Fatalf("network fee postings = %+v, want the first fee reversed and the re-inclusion's live", fees)
	}
}

// Only a reverted transaction re-included in a block may change its known outcome, and only to another known one.
func TestAKnownOutcomeChangesOnlyWithAReinclusionElsewhere(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	to := strings.ToLower(f.customerA)
	transaction := f.observedAt(t, 100, "0x"+strings.Repeat("e3", 32), chainevm.Observation{
		TxHash: "0x" + strings.Repeat("d5", 32), From: f.stranger, To: &to,
		ValueAtomic: "1000000000000000000", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
	})
	transactionID := writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
	// The rewind's UPDATE; it leaves the outcome alone.
	const revert = `
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = NULL, processed_position = NULL,
		       confirmed_at = NULL, reverted_at = now()
		 WHERE id = ?`
	elsewhere := func(succeeded, state string) string {
		counts := "current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count, " +
			"progress_percent = 0, confirmed_at = NULL"
		if state == "confirmed" {
			counts = "current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0, " +
				"progress_percent = 100, confirmed_at = now()"
		}
		return `
			UPDATE chain_transactions
			   SET succeeded = ` + succeeded + `, state = '` + state + `', reverted_at = NULL, ` + counts + `,
			       inclusion_block_id = NULL, inclusion_position = 101,
			       inclusion_block_hash = '0x` + strings.Repeat("e4", 32) + `',
			       required_position = 101 + required_confirmation_count - 1
			 WHERE id = ?`
	}
	// Each row is one every CHECK admits, and each breaks one condition of the guard's arm: only the guard refuses it.
	for _, test := range []struct {
		name     string
		reverted bool
		update   string
		admitted bool
	}{
		{"in place", false, `UPDATE chain_transactions SET succeeded = false WHERE id = ?`, false},
		{"re-included elsewhere after a reorg", true, elsewhere("false", "detected"), true},
		{"moved elsewhere while its inclusion stands", false, elsewhere("false", "detected"), false},
		{"re-included elsewhere as unknown", true, elsewhere("NULL", "detected"), false},
		{"re-included elsewhere already confirmed", true, elsewhere("false", "confirmed"), false},
		{"re-included with no inclusion", true, `
			UPDATE chain_transactions
			   SET succeeded = false, state = 'detected', reverted_at = NULL
			 WHERE id = ?`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				var err error
				// Rolled back either way, so each row starts from the same known outcome.
				_ = runtime.Transaction(func(tx *gorm.DB) error {
					if test.reverted {
						if err := tx.Exec(revert, transactionID).Error; err != nil {
							t.Fatalf("premise: revert the transaction: %v", err)
						}
					}
					err = tx.Exec(test.update, transactionID).Error
					return errors.New("roll back")
				})
				if test.admitted {
					if err != nil {
						t.Fatalf("a reverted transaction re-included elsewhere could not take that block's outcome: %v", err)
					}
					return
				}
				testutil.RequireRefusal(t, err, "55000", "known chain transaction receipt outcome is immutable",
					"change a known outcome "+test.name)
			})
		})
	}
}

// Re-included where it fails, a stranger's token transfer credits nothing: the credit the reorg took back stays taken.
func TestAReinclusionThatFailsKeepsItsCreditTakenBack(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	call := func(position int64, blockHash, fee string, succeeded bool) canonical.Transaction {
		contract := f.contract
		observation := chainevm.Observation{
			TxHash: "0x" + strings.Repeat("d9", 32), From: f.stranger, To: &contract,
			ValueAtomic: "0", FeeAtomic: fee, Input: "0x", Succeeded: succeeded,
		}
		if succeeded {
			observation.Logs = []chainevm.LogObservation{
				erc20TransferLog(3, f.contract, f.stranger, f.customerA, 10_000_000)}
		}
		return f.observedAt(t, position, blockHash, observation)
	}
	first := "0x" + strings.Repeat("c1", 32)
	transactionID, named := confirmAndName(t, f.db, f.blockchainID, chainevm.Stream,
		call(100, first, "21000000000000", true), f.addressMode())
	if len(named["transaction.confirmed"]) != 1 || f.ledger(t, f.token) != "10" {
		t.Fatalf("premise: the transfer named %+v and credited %s, want customer-a1's 10",
			named["transaction.confirmed"], f.ledger(t, f.token))
	}
	f.reorg(t, transactionID, first)

	again := call(101, "0x"+strings.Repeat("c2", 32), "26250000000000", false)
	writeAsScanner(t, f.db, f.blockchainID, again, f.addressMode())
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID, again.Block)

	var outcome struct {
		State     string `gorm:"column:state"`
		Succeeded bool   `gorm:"column:succeeded"`
	}
	if err := f.db.Raw(`SELECT state, succeeded FROM chain_transactions WHERE id = ?`, transactionID).
		Scan(&outcome).Error; err != nil {
		t.Fatal(err)
	}
	if outcome.State != "confirmed" || outcome.Succeeded {
		t.Fatalf("re-included transaction = %+v, want confirmed as failed", outcome)
	}
	if credited := f.ledger(t, f.token); credited != "0" {
		t.Fatalf("the failed re-inclusion left the token ledger at %s, want 0", credited)
	}
}

// Only a reverted transaction takes its new block's fee and events: while an inclusion stands, another block naming
// the transaction differently is a conflict, even with the first inclusion's events orphaned beside it.
func TestAnotherBlockWhileTheInclusionStandsIsAConflict(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, fee, value, field string
	}{
		{"at another fee", "31500000000000", "1000000000000000000", "transaction fee"},
		// The live transfer event must never be retired as if orphaned.
		{"moving another amount", "26250000000000", "2000000000000000000",
			"effect from:0x" + strings.Repeat("5e", 20) + " amount"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			deposit := func(position int64, blockHash, fee, value string) canonical.Transaction {
				to := strings.ToLower(f.customerA)
				return f.observedAt(t, position, blockHash, chainevm.Observation{
					TxHash: "0x" + strings.Repeat("d4", 32), From: f.stranger, To: &to,
					ValueAtomic: value, FeeAtomic: fee, Input: "0x", Succeeded: true,
				})
			}
			const ether = "1000000000000000000"
			first := "0x" + strings.Repeat("f1", 32)
			transactionID := writeAsScanner(t, f.db, f.blockchainID,
				deposit(100, first, "21000000000000", ether), f.addressMode())
			f.reorg(t, transactionID, first)
			writeAsScanner(t, f.db, f.blockchainID,
				deposit(101, "0x"+strings.Repeat("f2", 32), "26250000000000", ether), f.addressMode())

			writeErr := f.write(t, deposit(102, "0x"+strings.Repeat("f3", 32), test.fee, test.value))
			var conflict *canonical.ContentConflictError
			if !errors.As(writeErr, &conflict) || conflict.Field != test.field {
				t.Fatalf("another block while the re-inclusion stands: %v, want a conflict over the %s", writeErr, test.field)
			}
			var stored struct {
				RawFee    string `gorm:"column:raw_fee"`
				BlockHash string `gorm:"column:inclusion_block_hash"`
			}
			if err := f.db.Raw(`SELECT raw_fee, inclusion_block_hash FROM chain_transactions WHERE id = ?`,
				transactionID).Scan(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if stored.RawFee != "26250000000000" || stored.BlockHash != "0x"+strings.Repeat("f2", 32) {
				t.Fatalf("the standing inclusion became %+v, want block f2 at its own fee", stored)
			}
		})
	}
}

// One ether of txFill's hash from sender to recipient, through the real EVM decoder.
func (f evmCustomers) transferAt(
	t *testing.T, txFill string, position int64, blockHash, sender, recipient, fee string,
) canonical.Transaction {
	t.Helper()
	to := strings.ToLower(recipient)
	return f.observedAt(t, position, blockHash, chainevm.Observation{
		TxHash: "0x" + strings.Repeat(txFill, 32), From: sender, To: &to,
		ValueAtomic: "1000000000000000000", FeeAtomic: fee, Input: "0x", Succeeded: true,
	})
}

// A re-inclusion takes its block's fee and outcome, nothing else: one naming another party is a conflict.
func TestAReinclusionNamingAnotherPartyIsAConflict(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, field       string
		sender, recipient func(evmCustomers) string
	}{
		{"another sender", "transaction sender_address", func(f evmCustomers) string { return f.caller },
			func(f evmCustomers) string { return f.customerA }},
		{"another recipient", "transaction recipient_address", func(f evmCustomers) string { return f.stranger },
			func(f evmCustomers) string { return f.customerB }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			first := "0x" + strings.Repeat("e1", 32)
			transactionID := writeAsScanner(t, f.db, f.blockchainID,
				f.transferAt(t, "d3", 100, first, f.stranger, f.customerA, "21000000000000"), f.addressMode())
			f.reorg(t, transactionID, first)

			writeErr := f.write(t, f.transferAt(t, "d3", 101, "0x"+strings.Repeat("e2", 32),
				test.sender(f), test.recipient(f), "26250000000000"))
			var conflict *canonical.ContentConflictError
			if !errors.As(writeErr, &conflict) || conflict.Field != test.field {
				t.Fatalf("a re-inclusion naming %s: %v, want a conflict over the %s", test.name, writeErr, test.field)
			}
		})
	}
}

// A history walk takes a new fee or re-derives an orphaned event only in a block the scanner holds canonical: elsewhere
// one that disagrees conflicts, whoever calls the writer.
func TestAHistoryWalkOfABlockTheScannerDoesNotHoldRetiresNothing(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, fee, value, field string
	}{
		{"at another fee", "26250000000000", "1000000000000000000", "transaction fee"},
		{"moving another amount", "21000000000000", "2000000000000000000",
			"effect from:0x" + strings.Repeat("5e", 20) + " amount"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			transfer := func(position int64, blockHash, fee, value string) canonical.Transaction {
				to := strings.ToLower(f.customerA)
				return f.observedAt(t, position, blockHash, chainevm.Observation{
					TxHash: "0x" + strings.Repeat("d0", 32), From: f.stranger, To: &to,
					ValueAtomic: value, FeeAtomic: fee, Input: "0x", Succeeded: true,
				})
			}
			first := "0x" + strings.Repeat("e7", 32)
			transactionID := writeAsScanner(t, f.db, f.blockchainID,
				transfer(100, first, "21000000000000", "1000000000000000000"), f.addressMode())
			f.reorg(t, transactionID, first)

			walked := transfer(101, "0x"+strings.Repeat("e8", 32), test.fee, test.value)
			mustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, *walked.Block.ID)
			writeErr := writeAsWalk(t, f.db, f.blockchainID, walked, f.addressMode())
			var conflict *canonical.ContentConflictError
			if !errors.As(writeErr, &conflict) || conflict.Field != test.field {
				t.Fatalf("a history walk %s than the orphaned inclusion: %v, want a conflict over the %s",
					test.name, writeErr, test.field)
			}
		})
	}
}

// One transaction as a history walk writes it, as the runtime role: it names its block, never the scanner's row of it.
func writeAsWalk(
	t *testing.T, db *gorm.DB, network uuid.UUID, walked canonical.Transaction, options ...canonical.Option,
) (writeErr error) {
	t.Helper()
	walked.Block.ID = nil
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, options...)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr = writer.Write(t.Context(), canonical.Batch{
			BlockchainID: network, AllowlistRevision: 1, Source: models.ChainEventSourceIndexer,
			Provider: "history:test", Status: models.ChainEventStatusObserved,
			Finality:     models.ChainFinalityProvisional,
			Transactions: []canonical.Transaction{walked},
		})
	})
	return writeErr
}

// Only a transaction's own re-inclusion retires its orphaned events: another one reusing an event key conflicts.
func TestAnotherTransactionNeverRetiresAnOrphanedEvent(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomers(t)
	first := "0x" + strings.Repeat("e5", 32)
	transactionID := writeAsScanner(t, f.db, f.blockchainID,
		f.transferAt(t, "d2", 100, first, f.stranger, f.customerA, "21000000000000"), f.addressMode())
	f.reorg(t, transactionID, first)

	other := f.transferAt(t, "d1", 101, "0x"+strings.Repeat("e6", 32), f.stranger, f.customerA, "26250000000000")
	for index := range other.Events {
		other.Events[index].EventKey = strings.Replace(other.Events[index].EventKey,
			strings.Repeat("d1", 32), strings.Repeat("d2", 32), 1)
	}
	writeErr := f.write(t, other)
	var conflict *canonical.ContentConflictError
	if !errors.As(writeErr, &conflict) || conflict.Field != "chain_transaction_id" {
		t.Fatalf("another transaction under the orphaned event's key: %v, want a conflict over its transaction", writeErr)
	}
}

// The payout at a new canonical block, through the real Tron decoder: feeSun is what that block burned.
func (f tronReorgFixture) payoutAt(t *testing.T, position, feeSun int64, succeeded bool) canonical.Transaction {
	t.Helper()
	return f.payoutMovingAt(t, position, feeSun, succeeded, "2500000")
}

// valueSun "0" is a success that moved nothing, as a TRC-20 returning false leaves: the fee alone.
func (f tronReorgFixture) payoutMovingAt(
	t *testing.T, position, feeSun int64, succeeded bool, valueSun string,
) canonical.Transaction {
	t.Helper()
	blockHash := fmt.Sprintf("%064x", position)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, fmt.Sprintf("%064x", position-1))
	var destination string
	if err := f.db.Raw(`SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID).
		Row().Scan(&destination); err != nil {
		t.Fatal(err)
	}
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: f.assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(chaintron.Observation{
		TxHash: f.txHash, BlockHash: blockHash, BlockNumber: uint64(position),
		ContractType: chaintron.ContractTypeTransfer, From: f.signer.Address(), To: &destination,
		ValueSun: valueSun, FeeSun: strconv.FormatInt(feeSun, 10), Succeeded: succeeded,
	})
	if err != nil {
		t.Fatalf("decode the payout: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The scanner's rewind of the payout's block, as the runtime role: it keeps confirmed_at, as the rewind does.
func (f tronReorgFixture) rewind(t *testing.T, block canonical.BlockReference) {
	t.Helper()
	processor, err := NewProcessor(f.db, "tron-reinclusion-test")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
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
				 WHERE id = ?`, now, now, now, f.transactionID).Error; err != nil {
				return err
			}
			if err := processor.ReverseReorgTx(t.Context(), tx, f.transactionID, now); err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
				 WHERE chain_transaction_id = ?`, now, f.transactionID).Error; err != nil {
				return err
			}
			return tx.Exec(`UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`,
				*block.ID).Error
		}); err != nil {
			t.Fatalf("rewind the payout's block: %v", err)
		}
	})
}

// Claims, signs and broadcasts the fixture's payout; returns its hash.
func (f tronReorgFixture) broadcastPayout(t *testing.T) string {
	t.Helper()
	execution, err := f.store.Claim(context.Background(), "tron-worker", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}
	return prepared.TxHash
}

// Buries block position under the network's confirmation depth and confirms, as the runtime role.
func (f tronReorgFixture) confirmAt(t *testing.T, position int64) {
	t.Helper()
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chaintron.Stream, position)
	_, required, _ := confirmationPolicyHead(t, f.db, f.blockchainID)
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, chaintron.Stream, int64(required))
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "tron-reinclusion-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), f.blockchainID, chaintron.Stream); err != nil {
			t.Fatalf("confirm the payout at %d: %v", position, err)
		}
	})
}

// Tron burns what bandwidth and energy do not cover at that block, so a re-inclusion costs its own fee; a free payout
// settles with no fee posting at all.
func TestATronPayoutReincludedAtAnotherFeeChargesThatFee(t *testing.T) {
	t.Parallel()
	const matched = "settled by an earlier release's recovery on a transaction the restored database never signed, then dearer"
	for _, test := range []struct {
		name         string
		first, again int64
		failed       bool
		settled      string
		charged      string
	}{
		{"free, then burned where its bandwidth ran out", 0, 345_000, false, "2.5", "2.845"},
		{"paid, then free", 420_000, 0, false, "2.92", "2.5"},
		{"paid, then dearer", 420_000, 765_000, false, "2.92", "3.265"},
		{matched, 420_000, 765_000, false, "2.92", "3.265"},
		// A failed payout moved no principal: it charges only the fee, the re-inclusion's.
		{"failed, then failed dearer", 420_000, 765_000, true, "0.42", "0.765"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			f.txHash = f.broadcastPayout(t)
			first := f.payoutAt(t, 42, test.first, !test.failed)
			f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
			f.confirmAt(t, 42)
			if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
				t.Fatalf("settle the Tron withdrawal: %v", err)
			}
			settledAs := models.WithdrawalStatusConfirmed
			if test.failed {
				settledAs = models.WithdrawalStatusFailed
			}
			var status string
			if err := f.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID).Row().
				Scan(&status); err != nil || status != string(settledAs) {
				t.Fatalf("premise: the payout settled %q (%v), want %s", status, err, settledAs)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.settled {
				t.Fatalf("premise: the settled payout charged %s, want %s", charged, test.settled)
			}
			if test.name == matched {
				testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
					mustExec(t, tx, `UPDATE signed_transaction_intents SET tx_hash = repeat('ab', 32) WHERE withdrawal_id = ?`,
						f.withdrawalID)
				})
			}

			f.rewind(t, first.Block)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.settled {
				t.Fatalf("off chain the payout charges %s, want the %s it settled", charged, test.settled)
			}

			again := f.payoutAt(t, 70, test.again, !test.failed)
			writeAsScanner(t, f.db, f.blockchainID, again)
			f.confirmAt(t, 70)
			var landed struct {
				State  string `gorm:"column:state"`
				RawFee string `gorm:"column:raw_fee"`
			}
			if err := f.db.Raw(`SELECT state, raw_fee FROM chain_transactions WHERE id = ?`, f.transactionID).
				Scan(&landed).Error; err != nil {
				t.Fatal(err)
			}
			if landed.State != "confirmed" || landed.RawFee != strconv.FormatInt(test.again, 10) {
				t.Fatalf("the re-included payout = %+v, want confirmed at raw fee %d", landed, test.again)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s: what it moved, and the fee its block burned",
					charged, test.charged)
			}

			// A second reorg takes that landing: what the payout settled stands until it lands once more.
			f.rewind(t, again.Block)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.settled {
				t.Fatalf("off chain again the payout charges %s, want the %s it settled", charged, test.settled)
			}
			writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 160, test.again, !test.failed))
			f.confirmAt(t, 160)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("included a third time the payout charges %s, want %s", charged, test.charged)
			}
		})
	}
}

// Read for every transaction a rewind takes. Beside 3,000 settled payouts, on statistics from before them, on none and
// on fresh ones, the settlement that stands again is read by key.
func TestARewindReadsTheSettlementItRestoresByKey(t *testing.T) {
	t.Parallel()
	const settled = 3000
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	f.reincludeAt(t, first.Block, 70, 765_000, true)
	mustExec(t, f.db, `ANALYZE`)
	testutil.SettledCopies(t, f.db, f.withdrawalID, settled)
	testutil.WithTriggersDisabled(t, f.db, "ledger_postings", func(tx *gorm.DB) {
		mustExec(t, tx, `INSERT INTO ledger_postings
			SELECT (jsonb_populate_record(one, jsonb_build_object('id', gen_random_uuid(),
			           'withdrawal_id', md5('copy-w' || i)::uuid))).*
			  FROM ledger_postings AS one, generate_series(1, ?) AS i WHERE one.withdrawal_id = ?`, settled, f.withdrawalID)
	})

	tables := []string{"withdrawals", "ledger_postings", "chain_transactions", "signed_transaction_intents"}
	for _, statistics := range []struct{ label, sql string }{
		{"from before the payouts", ""},
		{"none", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
			WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
		{"fresh", `ANALYZE`},
	} {
		if statistics.sql != "" {
			mustExec(t, f.db, statistics.sql)
		}
		rolledBack := errors.New("rolled back")
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			mustExec(t, tx, `UPDATE chain_transactions SET state = 'reverted', inclusion_block_id = NULL,
				inclusion_position = NULL, inclusion_block_hash = NULL, current_confirmation_count = 0,
				remaining_confirmation_count = required_confirmation_count, progress_percent = 0, required_position = NULL,
				processed_position = NULL, scanner_stale = true, scanner_lag = NULL, reverted_at = clock_timestamp(),
				confirmation_calculated_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, f.transactionID)
			before := testutil.RowsRead(t, tx, tables...)
			turned, err := turnedSettlement(tx, f.transactionID)
			if err != nil {
				return err
			}
			if read := testutil.RowsRead(t, tx, tables...) - before; len(turned) != 1 || read > 60 {
				t.Errorf("statistics %s: %d charges to restore from %d rows, want the fee beside %d settled payouts",
					statistics.label, len(turned), read, settled)
			} else {
				t.Logf("statistics %s: %d rows", statistics.label, read)
			}
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatalf("statistics %s: %v", statistics.label, err)
		}
	}
}

// Re-included at a fee past its 1.1 TRX hold, the payout posts the fee its block burned beside the incident naming
// the overrun, as settlement names it.
func TestATronPayoutReincludedPastItsFeeHoldNamesTheOverrun(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	f.txHash = f.broadcastPayout(t)
	first := f.payoutAt(t, 42, 420_000, true)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
	f.confirmAt(t, 42)
	if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
	f.rewind(t, first.Block)
	writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 1_500_000, true))
	f.confirmAt(t, 70)
	if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "4" {
		t.Errorf("the re-included payout charges %s, want 4: what it moved, and the fee its block burned", charged)
	}
	if got := transactionIncidents(t, f.db, f.transactionID); got != "fee_hold_overrun:-0.4" {
		t.Errorf("incidents %s, want the 0.4 TRX past the fee hold named", got)
	}
}

// Reorganised out before it settled, the payout settles once, at the fee its re-inclusion burned.
func TestAnUnsettledTronPayoutReincludedAtAnotherFeeSettlesThatFeeOnce(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	f.txHash = f.broadcastPayout(t)
	first := f.payoutAt(t, 42, 420_000, true)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
	f.rewind(t, first.Block)
	if got := payoutState(t, f.db, f.withdrawalID); !strings.HasPrefix(got, "broadcast/-") {
		t.Fatalf("premise: after the reorg the payout is %q, want broadcast", got)
	}

	writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 765_000, true))
	f.confirmAt(t, 70)
	if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the re-included Tron withdrawal: %v", err)
	}
	assertWithdrawalConfirmed(t, f.db, f.withdrawalID)
	if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "3.265" {
		t.Fatalf("the payout charges %s, want 3.265: the principal and the re-inclusion's fee, once", charged)
	}
}
