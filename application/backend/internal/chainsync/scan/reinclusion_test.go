package scan

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

type feeRow struct {
	EventKey  string `gorm:"column:event_key"`
	Status    string `gorm:"column:status"`
	RawAmount string `gorm:"column:raw_amount"`
}

func (f scannerFixture) feeEvents(t *testing.T, txHash string) []feeRow {
	t.Helper()
	var rows []feeRow
	if err := f.db.Raw(`
		SELECT event.event_key, event.status, effect.raw_amount
		  FROM chain_events AS event
		  JOIN chain_effects AS effect ON effect.event_id = event.id
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ? AND effect.kind = 'fee'
		 ORDER BY event.status, event.event_key`, f.blockchainID, txHash).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

type inclusionRow struct {
	State     string `gorm:"column:state"`
	BlockHash string `gorm:"column:block_hash"`
	RawFee    string `gorm:"column:raw_fee"`
}

func (f scannerFixture) inclusion(t *testing.T, txHash string) inclusionRow {
	t.Helper()
	var row inclusionRow
	if err := f.db.Raw(`
		SELECT state, COALESCE(inclusion_block_hash, '') AS block_hash, COALESCE(raw_fee, '') AS raw_fee
		  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash).
		Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// A reorg re-includes our transaction one block later, where it costs another fee (an EIP-1559 base fee, Tron's
// resource prices): the transaction takes the new block's fee and the chain keeps scanning.
func TestAReinclusionAtAnotherFeeKeepsTheChainScanning(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2 := testHash(1), testHash(20)
	txHash := testHash(202)
	fixture.source.setBlock(transferBlock(2, old2, hash1, txHash))
	fixture.source.setHeads(2, old2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Block 2 is replaced by an empty 2', and the transaction lands in block 3.
	new2, hash3 := testHash(21), testHash(30)
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	block3 := transferBlock(3, hash3, new2, txHash)
	block3.Observations[0].FeeAtomic = "26250000000000" // 21000 gas at 1.25 gwei instead of 1 gwei
	fixture.source.setBlock(block3)
	fixture.source.setHeads(3, hash3)

	var outcomes []Outcome
	for step := 0; step < 3; step++ {
		result, err := fixture.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("step %d after the reorg: %v", step, err)
		}
		outcomes = append(outcomes, result.Outcome)
	}
	if want := []Outcome{OutcomeRewound, OutcomeBlock, OutcomeBlock}; !slices.Equal(outcomes, want) {
		t.Fatalf("scanner steps = %v, want %v", outcomes, want)
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.HaltedAt != nil || checkpoint.NextPosition != 4 {
		t.Fatalf("checkpoint after the re-inclusion = halted %v, next %d", checkpoint.HaltedAt != nil, checkpoint.NextPosition)
	}
	if got := fixture.inclusion(t, txHash); got != (inclusionRow{"detected", hash3, "26250000000000"}) {
		t.Fatalf("re-included transaction = %+v, want detected at block 3 with the new fee", got)
	}
	// The live fee event holds the new fee; the first inclusion's stays orphaned under a retired key.
	fees := fixture.feeEvents(t, txHash)
	if len(fees) != 2 || fees[0] != (feeRow{"test:" + txHash + ":fee", "canonical", "-26250000000000"}) ||
		fees[1].Status != "orphaned" || fees[1].RawAmount != "-21000000000000" ||
		fees[1].EventKey == fees[0].EventKey {
		t.Fatalf("fee events = %+v", fees)
	}
	// The transfer did not change: it is the same event, re-anchored at block 3, not a re-derived copy.
	var transfers []struct {
		EventKey  string `gorm:"column:event_key"`
		Status    string `gorm:"column:status"`
		BlockHash string `gorm:"column:block_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT event.event_key, event.status, event.block_hash
		  FROM chain_events AS event
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ? AND event.event_kind = 'test_native_transfer'`,
		fixture.blockchainID, txHash).Scan(&transfers).Error; err != nil {
		t.Fatal(err)
	}
	if len(transfers) != 1 || transfers[0].EventKey != "test:"+txHash+":native:root" ||
		transfers[0].Status != "canonical" || transfers[0].BlockHash != hash3 {
		t.Fatalf("transfer events = %+v, want the one event re-anchored at block 3", transfers)
	}
	var conflicts int64
	if err := fixture.db.Model(&models.ChainIngestConflict{}).Where("blockchain_id = ?", fixture.blockchainID).
		Count(&conflicts).Error; err != nil {
		t.Fatal(err)
	}
	if conflicts != 0 {
		t.Fatalf("the re-inclusion recorded %d ingest conflicts", conflicts)
	}
}

// A chain halted at such a re-inclusion's block resumes once the halt is cleared, and never re-halts.
func TestAChainHaltedOnAReinclusionAtAnotherFeeResumesOnceCleared(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2, new2, hash3 := testHash(1), testHash(20), testHash(21), testHash(30)
	txHash := testHash(202)
	fixture.source.setBlock(transferBlock(2, old2, hash1, txHash))
	fixture.source.setHeads(2, old2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	block3 := transferBlock(3, hash3, new2, txHash)
	block3.Observations[0].FeeAtomic = "26250000000000"
	fixture.source.setBlock(block3)
	fixture.source.setHeads(3, hash3)
	for step := 0; step < 2; step++ {
		if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
			t.Fatalf("rewind and block 2', step %d: %v", step, err)
		}
	}
	// The halt: block 3 refused and the checkpoint halted before it.
	checkpoint := fixture.checkpoint(t)
	if err := fixture.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'canonical_content_conflict'
		 WHERE id = ? AND next_position = 3`, checkpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("premise: the halted checkpoint scanned on: %v", err)
	}
	// ops.ClearHalt's UPDATE.
	if err := fixture.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET halted_at = NULL, halt_reason = NULL, last_error = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND halted_at IS NOT NULL`, checkpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeBlock {
		t.Fatalf("the cleared chain re-read block 3: %+v, %v", result, err)
	}
	after, got := fixture.checkpoint(t), fixture.inclusion(t, txHash)
	if after.HaltedAt != nil || got != (inclusionRow{"detected", hash3, "26250000000000"}) {
		t.Fatalf("after Clear halt: halted %v, transaction %+v", after.HaltedAt != nil, got)
	}
}

// Two observations of one block must agree: the same block served back with another fee is a conflict.
func TestTheSameBlockServedWithAnotherFeeStillHalts(t *testing.T) {
	for _, test := range []struct {
		name     string
		feeAgain string
		halts    bool
	}{
		{"the same fee", "21000000000000", false},
		{"another fee", "26250000000000", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newScannerFixture(t, 8, nil)
			hash1, old2, new2, hash3 := testHash(1), testHash(20), testHash(21), testHash(30)
			txHash := testHash(202)
			fixture.source.setBlock(transferBlock(2, old2, hash1, txHash))
			fixture.source.setHeads(2, old2)
			if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Away to an empty 2'...
			fixture.source.setBlock(emptyBlock(2, new2, hash1))
			fixture.source.setHeads(2, new2)
			for step := 0; step < 2; step++ {
				if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
					t.Fatalf("reorg away, step %d: %v", step, err)
				}
			}
			// ...and back to the first block 2, whose node now reports test.feeAgain.
			again := transferBlock(2, old2, hash1, txHash)
			again.Observations[0].FeeAtomic = test.feeAgain
			fixture.source.setBlock(again)
			fixture.source.setBlock(emptyBlock(3, hash3, old2))
			fixture.source.setHeads(3, hash3)
			var stepErr error
			for step := 0; step < 3 && stepErr == nil; step++ {
				_, stepErr = fixture.scanner.RunOnce(context.Background())
			}
			var conflict *canonical.ContentConflictError
			halted := errors.As(stepErr, &conflict)
			if halted != test.halts || (halted && conflict.Reason != "event_content_mismatch") {
				t.Fatalf("block 2 served back with fee %s: error %v, want halt=%v on event_content_mismatch",
					test.feeAgain, stepErr, test.halts)
			}
			if checkpoint := fixture.checkpoint(t); (checkpoint.HaltedAt != nil) != test.halts {
				t.Fatalf("checkpoint halted=%v, want %v", checkpoint.HaltedAt != nil, test.halts)
			}
		})
	}
}
