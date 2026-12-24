package scan

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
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
	for step := range 3 {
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
	for step := range 2 {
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

// A block's answer stands: orphaned and served back with another fee, outcome or amount, or without a payment it held,
// it halts, whatever the blocks between said, while each of them may name the transaction otherwise.
func TestABlockServedBackWithAnotherAnswerHalts(t *testing.T) {
	type answer struct {
		fee, value string
		succeeded  bool
	}
	const ether, two, three = "1000000000000000000", "2000000000000000000", "3000000000000000000"
	const fee, dearer = "21000000000000", "26250000000000"
	first := &answer{fee, ether, true}
	for _, test := range []struct {
		name                 string
		first, between, back *answer
		// The field that halts it, empty where nothing differs.
		differs string
	}{
		{"the same answer", first, nil, first, ""},
		{"another fee", first, nil, &answer{dearer, ether, true}, "transaction fee"},
		{"failed where it succeeded", first, nil, &answer{fee, ether, false}, "transaction succeeded"},
		{"succeeded where it failed", &answer{fee, ether, false}, nil, first, "transaction succeeded"},
		{"another amount", first, nil, &answer{fee, two, true}, "effect from:" + testAddress(1) + " amount"},
		{"the same answer after a block charging another fee", first, &answer{dearer, ether, true}, first, ""},
		{"the same answer after a block where it failed", first, &answer{dearer, ether, false}, first, ""},
		{"the same answer after a block where it failed at the same fee", first, &answer{fee, ether, false}, first, ""},
		{"the same answer after a block moving another amount", first, &answer{fee, two, true}, first, ""},
		{"another amount and fee after a block moving a third", first, &answer{fee, two, true}, &answer{dearer, three, true}, "transaction fee"},
		{"another amount after a block moving a third", first, &answer{fee, two, true}, &answer{fee, three, true}, "effect from:" + testAddress(1) + " amount"},
		{"the same answer after a block with the same answer", first, first, first, ""},
		{"another fee after a block with the same answer", first, first, &answer{dearer, ether, true}, "transaction fee"},
		{"failed after a block with the same answer", first, first, &answer{fee, ether, false}, "transaction succeeded"},
		{"failed after a block where it failed", first, &answer{fee, ether, false}, &answer{fee, ether, false}, "transaction succeeded"},
		{"another amount after a block with the same answer", first, first, &answer{fee, two, true}, "effect from:" + testAddress(1) + " amount"},
		{"gone", first, nil, nil, "event"},
		{"gone after a block with the same answer", first, first, nil, "event"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newScannerFixture(t, 8, nil)
			hash1, old2, new2 := testHash(1), testHash(20), testHash(21)
			txHash := testHash(202)
			serve := func(hash string, given *answer) {
				block := emptyBlock(2, hash, hash1)
				if given != nil {
					block = transferBlock(2, hash, hash1, txHash)
					observation := &block.Observations[0]
					observation.FeeAtomic, observation.ValueAtomic, observation.Succeeded = given.fee, given.value, given.succeeded
				}
				fixture.source.setBlock(block)
				fixture.source.setHeads(2, hash)
			}
			serve(old2, test.first)
			if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Away to another block 2, and back to the first one.
			serve(new2, test.between)
			for step := range 2 {
				if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
					t.Fatalf("reorg away, step %d: %v", step, err)
				}
			}
			serve(old2, test.back)
			var stepErr error
			for step := 0; step < 2 && stepErr == nil; step++ {
				_, stepErr = fixture.scanner.RunOnce(context.Background())
			}
			var conflict *canonical.ContentConflictError
			if (test.differs == "") != (stepErr == nil) ||
				(test.differs != "" && (!errors.As(stepErr, &conflict) || conflict.Field != test.differs)) {
				t.Fatalf("block 2 served back with %+v: error %v, want a halt over %q", test.back, stepErr, test.differs)
			}
			if checkpoint := fixture.checkpoint(t); (checkpoint.HaltedAt != nil) != (test.differs != "") {
				t.Fatalf("checkpoint halted=%v, want a halt over %q", checkpoint.HaltedAt != nil, test.differs)
			}
			if test.differs != "" {
				return
			}
			// One live event, moving what block 2 now says.
			var moved []string
			if err := fixture.db.Raw(`
				SELECT effect.raw_amount FROM chain_events AS event JOIN chain_effects AS effect ON effect.event_id = event.id
				 WHERE event.blockchain_id = ? AND event.status = 'canonical' AND effect.effect_key = ?`,
				fixture.blockchainID, "to:"+testAddress(2)).Scan(&moved).Error; err != nil {
				t.Fatal(err)
			}
			if len(moved) != 1 || moved[0] != test.back.value {
				t.Fatalf("the live events of block 2 move %v, want %s alone", moved, test.back.value)
			}
		})
	}
}

// A transaction that touches no tracked address any more, as after the treasury moved, is not missing from the block
// that comes back.
func TestABlockServedBackMayLeaveOutWhatIsNoLongerTracked(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2, new2, txHash := testHash(1), testHash(20), testHash(21), testHash(202)
	fixture.runBlock(t, fixture.scanner, transferBlock(2, old2, hash1, txHash))
	fixture.serve(t, emptyBlock(2, new2, hash1))
	testutil.MustExec(t, fixture.db, `ALTER TABLE chain_signer_bindings DISABLE TRIGGER USER`)
	testutil.MustExec(t, fixture.db, `UPDATE chain_signer_bindings SET main_address = ? WHERE blockchain_id = ?`,
		testAddress(9), fixture.blockchainID)
	fixture.serve(t, transferBlock(2, old2, hash1, txHash))
}

// An event of another allowlist revision may no longer decode, so the block that comes back without it is no conflict.
func TestABlockServedBackMayLeaveOutAnotherRevisionsEvent(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2, new2 := testHash(1), testHash(20), testHash(21)
	fixture.runBlock(t, fixture.scanner, transferBlock(2, old2, hash1, testHash(202)))
	fixture.serve(t, emptyBlock(2, new2, hash1))
	testutil.MustExec(t, fixture.db, `
		INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, content_hash, created_by, activated_at, created_at)
		SELECT blockchain_id, 2, manifest, content_hash || '2', created_by, activated_at, created_at
		  FROM asset_allowlist_revisions WHERE blockchain_id = ?`, fixture.blockchainID)
	testutil.MustExec(t, fixture.db, `ALTER TABLE chain_events DISABLE TRIGGER USER`)
	testutil.MustExec(t, fixture.db, `UPDATE chain_events SET allowlist_revision = 2 WHERE blockchain_id = ?`, fixture.blockchainID)
	fixture.serve(t, emptyBlock(2, old2, hash1))
}

// The first answer is a history walk's: the scanner holds the block empty of the payment until a reorg returns to it.
func TestABlockServedBackAgainstAHistoryWalksAnswer(t *testing.T) {
	for name, test := range map[string]struct {
		amount string
		halts  bool
	}{
		"another amount":             {"2000000000000000000", true},
		"still without the transfer": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newScannerFixture(t, 8, nil)
			hash1, old2, new2, txHash := testHash(1), testHash(20), testHash(21), testHash(202)
			fixture.runBlock(t, fixture.scanner, emptyBlock(2, old2, hash1))
			var walked canonical.Transaction
			if _, err := transferBlock(2, old2, hash1, txHash).Replay(func(observation testObservation) error {
				decoded, err := fixture.decoder.Decode(observation)
				if err != nil {
					return err
				}
				walked, err = CanonicalTransaction(decoded, nil, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.writer.Write(context.Background(), canonical.Batch{
				BlockchainID: fixture.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceIndexer, Provider: "walk",
				Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
				Transactions: []canonical.Transaction{walked},
			}); err != nil {
				t.Fatal(err)
			}
			fixture.serve(t, emptyBlock(2, new2, hash1))
			if !test.halts {
				fixture.serve(t, emptyBlock(2, old2, hash1))
				return
			}
			back := transferBlock(2, old2, hash1, txHash)
			back.Observations[0].ValueAtomic = test.amount
			fixture.source.setBlock(back)
			fixture.source.setHeads(2, old2)
			_, err := fixture.scanner.RunOnce(context.Background())
			if err == nil {
				_, err = fixture.scanner.RunOnce(context.Background())
			}
			if !errors.Is(err, canonical.ErrContentConflict) || fixture.checkpoint(t).HaltedAt == nil {
				t.Fatalf("another amount than the walk read in that block: %v, want a halt", err)
			}
		})
	}
}

// serve replaces the tip, block 2, with another and scans until it is committed.
func (f *scannerFixture) serve(t *testing.T, block BlockEnvelope[testObservation]) {
	t.Helper()
	f.source.setBlock(block)
	f.source.setHeads(2, block.Hash)
	for range 2 {
		if _, err := f.scanner.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if checkpoint := f.checkpoint(t); checkpoint.HaltedAt != nil || checkpoint.NextPosition != 3 || *checkpoint.LastBlockHash != block.Hash {
		t.Fatalf("checkpoint halted=%v at %d, want block 2 committed", checkpoint.HaltedAt != nil, checkpoint.NextPosition)
	}
}
