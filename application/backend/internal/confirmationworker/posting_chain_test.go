package confirmationworker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The deposit's one posting root and the transaction it posts.
func depositRoot(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, hash string) (models.LedgerPosting, uuid.UUID) {
	t.Helper()
	var root models.LedgerPosting
	if err := db.Raw(`
		SELECT posting.* FROM ledger_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS payment ON payment.id = event.chain_transaction_id
		 WHERE payment.blockchain_id = ? AND payment.tx_hash = ?`, blockchainID, hash).Scan(&root).Error; err != nil {
		t.Fatal(err)
	}
	var transactionID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		blockchainID, hash).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	return root, transactionID
}

// The postings below root, in chain order, and the direction of each.
func reversalChain(t *testing.T, db *gorm.DB, root uuid.UUID) []string {
	t.Helper()
	var directions []string
	if err := db.Raw(`
		WITH RECURSIVE chain AS (
		    SELECT id, direction::text, 0 AS depth FROM ledger_postings WHERE id = ?
		    UNION ALL
		    SELECT posting.id, posting.direction::text, chain.depth + 1
		      FROM ledger_postings AS posting JOIN chain ON posting.reverses_posting_id = chain.id)
		SELECT direction FROM chain ORDER BY depth`, root).Scan(&directions).Error; err != nil {
		t.Fatal(err)
	}
	return directions
}

// Each reorg that takes a posted effect back, and each confirmation that posts it again, adds a link to its
// reversal chain. With 32 such cycles behind it, the walk stopped at a fixed depth of 64 before it looked for a child,
// and the scanner halted on the next rewind. Earlier cycles are written as the ledger writes them; the last one runs
// through the live scanner and the confirmation lane.
func TestAnEffectReorgedAndConfirmedAgainAnyNumberOfTimesKeepsTheScannerRunning(t *testing.T) {
	t.Parallel()
	for _, cycles := range []int{33, 64} {
		t.Run(fmt.Sprintf("%d cycles", cycles), func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
				Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
				TxHash: fmt.Sprintf("0x%064x", 0xc18), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
			node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
				payload: []chainevm.Observation{deposit}, stamp: stampEVM, prefix: "0x",
				started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
			_, run := bscScanner(t, f, node)
			processor, err := NewProcessor(runtimeConnection(t, f.db), "posting-chain")
			if err != nil {
				t.Fatal(err)
			}
			confirm := evmConfirmation(processor, f.blockchainID)
			node.move("a", 12)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
			confirmWithin(t, confirm, 4, func() bool { return postedFor(t, f.db, f.blockchainID, deposit.TxHash).Roots == 1 })

			root, transactionID := depositRoot(t, f.db, f.blockchainID, deposit.TxHash)
			now := time.Now().UTC()
			leaf := root
			for link := range 2 * (cycles - 1) {
				action, reason := "ledger.chain_effects.reversed", "canonical_chain_reorg"
				if link%2 == 1 {
					action, reason = "ledger.chain_effects.reapplied", "canonical_chain_reinclusion"
				}
				if err := f.db.Transaction(func(tx *gorm.DB) error {
					audit, err := appendChainEffectCycleAudit(tx, "posting-chain", transactionID, deposit.TxHash, nil,
						action, reason, now)
					if err != nil {
						return err
					}
					if err := appendExactPostingReversal(tx, "posting-chain", leaf, audit, now); err != nil {
						return err
					}
					var next models.LedgerPosting
					if err := tx.Where("reverses_posting_id = ?", leaf.ID).First(&next).Error; err != nil {
						return err
					}
					leaf = next
					return nil
				}); err != nil {
					t.Fatalf("write link %d of the earlier cycles: %v", link, err)
				}
			}

			// The last cycle: fork b takes block 12 back, then carries the deposit at 13 and confirms it there.
			node.move("b", 14)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)
			confirmWithin(t, confirm, 4, func() bool {
				return postedFor(t, f.db, f.blockchainID, deposit.TxHash).State == "confirmed" &&
					len(reversalChain(t, f.db, root.ID)) == 2*cycles+1
			})
			chain := reversalChain(t, f.db, root.ID)
			if chain[len(chain)-1] != string(root.Direction) {
				t.Fatalf("after %d cycles the chain ends %s, want the root's %s: the deposit stands once",
					cycles, chain[len(chain)-1], root.Direction)
			}
			var halted string
			if err := f.db.Raw(`SELECT COALESCE(halt_reason, '-') FROM chain_sync_checkpoints
				WHERE blockchain_id = ? AND stream = ?`, f.blockchainID, chainevm.Stream).Row().Scan(&halted); err != nil {
				t.Fatal(err)
			}
			if halted != "-" {
				t.Fatalf("the scanner halted as %s after %d cycles of one effect", halted, cycles)
			}
		})
	}
}

// A cycle is the one chain the walk refuses. No posting the ledger writes can form one, so this one is written with
// the posting triggers off: a reversal of itself.
func TestAReversalChainThatCyclesIsRefused(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
		Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
		TxHash: fmt.Sprintf("0x%064x", 0xc19), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	node := &forkingNode[chainevm.Observation]{tip: 12, fork: "a", at: map[string]uint64{"a": 12}, payload: []chainevm.Observation{deposit},
		stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "posting-cycle")
	if err != nil {
		t.Fatal(err)
	}
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 4, func() bool {
		return postedFor(t, f.db, f.blockchainID, deposit.TxHash).Roots == 1
	})
	root, transactionID := depositRoot(t, f.db, f.blockchainID, deposit.TxHash)
	looped := uuid.New()
	// Bounded, so a walk that never notices the cycle fails here instead of running on.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		audit, err := appendChainEffectCycleAudit(tx, "posting-cycle", transactionID, deposit.TxHash, nil,
			"ledger.chain_effects.reversed", "canonical_chain_reorg", time.Now().UTC())
		if err != nil {
			return err
		}
		if err := tx.Exec(`ALTER TABLE ledger_postings DISABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
				source_type, at_treasury, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
			VALUES (?, ?, ?, ?, 'debit', ?, 'reversal', 'reversal', false, ?, ?, 'posting-cycle', now(), now())`,
			looped, root.LedgerAccountID, root.BlockchainID, root.ChainAssetID, root.Amount.String(), audit,
			looped).Error; err != nil {
			return err
		}
		_, err = lockPostingChainLeaves(tx, []models.LedgerPosting{{ID: looped}})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "is reached twice in its own reversal chain") {
		t.Fatalf("a posting that reverses itself = %v, want the cycle refused", err)
	}
}

// A payment's posting, its reversal by a reorg and its return, each stopped by a session that holds the asset's ledger
// account: its time is later than that session's, as the ledger took it in later. reverse-gap-credit reads what came in
// since a credit by these times.
func TestAPostingsTimeIsLaterThanWhatItWaitedFor(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), ?, ?)`,
		f.blockchainID, f.token)
	oldID := f.liveBlock(t, fencedOld, "canonical")
	for _, step := range []struct {
		name string
		post func()
	}{
		{"the payment", func() { f.scanned(t, oldID, f.tokenPayment(fencedOld, rereadFee, 5_000_000)) }},
		{"its reversal", func() { f.rewindBlock100(t, oldID, fencedOld) }},
		{"its return", func() {
			f.scanned(t, f.liveBlock(t, fencedNew, "canonical"), f.tokenPayment(fencedNew, rereadFee, 5_000_000))
		}},
	} {
		held := f.db.Begin()
		defer held.Rollback()
		mustExec(t, held, `SELECT 1 FROM ledger_accounts WHERE chain_asset_id = ? FOR UPDATE`, f.token)
		posted := make(chan struct{})
		go func() { defer close(posted); step.post() }()
		waitForLockWait(t, f.db)
		var freed time.Time
		if err := held.Raw(`SELECT clock_timestamp()`).Row().Scan(&freed); err != nil {
			t.Fatal(err)
		}
		if err := held.Commit().Error; err != nil {
			t.Fatal(err)
		}
		<-posted
		var later int64
		if err := f.db.Raw(`SELECT count(*) FROM ledger_postings WHERE chain_asset_id = ? AND created_at > ?`,
			f.token, freed).Row().Scan(&later); err != nil || later != 1 {
			t.Errorf("%s: %d postings after the wait (%v), want its own", step.name, later, err)
		}
	}
}
