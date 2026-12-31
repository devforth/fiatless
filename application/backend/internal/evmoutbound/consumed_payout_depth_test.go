package evmoutbound

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A lane that does not know the depth its scanner follows would read nonce evidence at the count alone.
func TestAWorkerWithoutTheScannersReorgDepthIsRefused(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	networks := map[uuid.UUID]Network{fixture.blockchainID: {
		Provider: preparationProviderID, Node: &fakeOutboundNode{},
		Signer: testWallet(t, strings.Repeat("1", 64)), Policy: testOutboundPolicy(),
	}}
	config := WorkerConfig{
		Owner: "depth-worker", LeaseDuration: 2 * defaultOutboundBroadcastTimeout,
		ObservationTimeout: time.Second, BroadcastTimeout: time.Second, RetryDelay: time.Second,
	}
	if _, err := NewWorkerWithConfig(fixture.store, config, networks); err == nil ||
		!strings.Contains(err.Error(), "invalid EVM withdrawal worker configuration") {
		t.Fatalf("a worker with no reorg depth: %v, want the configuration refusal", err)
	}
	config.ReorgDepth = testReorgDepth
	if _, err := NewWorkerWithConfig(fixture.store, config, networks); err != nil {
		t.Fatalf("control: the same worker with its depth: %v", err)
	}
}

// A block the confirmation count buries but a followed reorg can still take proves nothing yet. The proof read
// there is kept, and counts once one more block sinks it below the depth; an equal answer there records nothing.
func TestAProofCountsOnlyOnceItsBlockSinksBelowTheDepth(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	// Block 1 is confirmed by a one-block count, and the nonce is taken there; the scanner follows one block of reorg.
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	node := evictionNode(signed)
	node.noncesAt = map[common.Hash]uint64{hashes[0]: signed.Nonce(), hashes[1]: signed.Nonce() + 1}
	reconcilePayouts(t, fixture.preparationFixture, node, 1)
	recorded := func() string {
		var proofs []string
		if err := fixture.db.Raw(`SELECT block_position || '/' || followed_reorg_depth
			FROM evm_nonce_consumption_proofs WHERE blockchain_id = ?`, fixture.blockchainID).Scan(&proofs).Error; err != nil {
			t.Fatal(err)
		}
		return strings.Join(proofs, ",")
	}
	if got := recorded(); got != "1/1" {
		t.Fatalf("proofs %v, want the confirmed block 1 naming depth 1", got)
	}
	_, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "on a proof a followed reorg can take")

	// One more block puts it below the reorg depth: the equal answer there records nothing, and the door acts on that
	// proof.
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth+1)
	node.noncesAt[hashes[testReorgDepth+1]] = signed.Nonce() + 1
	reconcilePayouts(t, fixture.preparationFixture, node, 1)
	if got := recorded(); got != "1/1" {
		t.Fatalf("an equal answer a block on left proofs %s, want the first alone", got)
	}
	if _, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID); err != nil ||
		actedOnProof(t, fixture.db, fixture.prepared.WithdrawalID) != "1/8" {
		t.Fatalf("the door = %v once the proof sank, want the payout failed on block 1", err)
	}
}

// The schema records a proof at a confirmed block, and takes a payout's nonce only on one that names a depth and has
// sunk below it.
func TestTheSchemaTakesAPayoutsNonceOnlyOnAProofBelowItsDepth(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	tip := int64(testReorgDepth + 1)
	// A count of two: the tip is not confirmed yet.
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, tip)
	nonce := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()).Nonce()
	proof := func(position int64, depth uint64) ConsumedNonceCheck {
		var block struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
			fixture.blockchainID, position).Scan(&block).Error; err != nil {
			t.Fatal(err)
		}
		return ConsumedNonceCheck{BlockchainID: fixture.blockchainID, Address: fixture.signerAddress,
			Nonce: fmt.Sprint(nonce), BlockID: block.ID, BlockPosition: position,
			BlockHash: strings.ToLower(hashes[position].Hex()), ReorgDepth: depth}
	}
	record := func(check ConsumedNonceCheck) error {
		var err error
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = RecordNonceConsumption(runtime, check, nonce+1, preparationProviderID, "probe")
		})
		return err
	}
	testutil.RequireRefusal(t, record(proof(tip, testReorgDepth)), "23514",
		"a nonce is proven consumed only at a canonical block the chain has confirmed",
		"record a proof above the confirmed block")
	// A count of one confirms the tip: a proof is recorded there, where a full node keeps state, above the depth.
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
	if err := record(proof(tip, testReorgDepth)); err != nil {
		t.Fatalf("record a proof at the confirmed block: %v", err)
	}
	_, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "on a proof above its depth")
	testutil.RequireRefusal(t, fixture.db.Exec(`
		UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = clock_timestamp()
		 WHERE withdrawal_id = ?`, fixture.prepared.WithdrawalID).Error, "55000",
		"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
		"replace a payout's allocation on a proof above its depth")
	negative := proof(1, 0)
	testutil.RequireRefusal(t, fixture.db.Exec(`
		INSERT INTO evm_nonce_consumption_proofs (blockchain_id, address, nonce, block_id, block_position, block_hash,
		                                          account_nonce, provider, observed_by, followed_reorg_depth)
		VALUES (?, ?, ?::numeric, ?, 1, ?, ?::numeric, 'probe', 'probe', -1)`, fixture.blockchainID,
		fixture.signerAddress, negative.Nonce, negative.BlockID, negative.BlockHash, fmt.Sprint(nonce+1)).Error,
		"23514", "ck_evm_nonce_consumption_proofs_depth", "record a proof naming a negative depth")
	// A proof that names no depth claims only the count: admitted, and never enough to fail a payout, sunk or not.
	if err := record(proof(1, 0)); err != nil {
		t.Fatalf("record a count-only proof: %v", err)
	}
	_, err = opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "on a count-only proof")
	testutil.RequireRefusal(t, fixture.db.Exec(`
		UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = clock_timestamp()
		 WHERE withdrawal_id = ?`, fixture.prepared.WithdrawalID).Error, "55000",
		"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
		"replace a payout's allocation on a count-only proof")

	// Control: a proof sunk below its depth fails the payout, and the door reports that one, not a newer one that
	// has not sunk or names no depth.
	if err := record(proof(0, testReorgDepth)); err != nil {
		t.Fatalf("record a proof below its depth: %v", err)
	}
	if _, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID); err != nil ||
		actedOnProof(t, fixture.db, fixture.prepared.WithdrawalID) != "0/8" {
		t.Fatalf("the door = %v, want the payout failed on the proof at block 0", err)
	}
}

// A rewind lowers the scanner's next block, so a proof once below the depth can stand above it again: it no longer
// fails a payout, while one still below does.
func TestAProofARewindLeftAboveTheDepthNoLongerFailsAPayout(t *testing.T) {
	t.Parallel()
	for name, older := range map[string]bool{"only that proof": false, "an older proof below the depth too": true} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			tip := int64(testReorgDepth + 2)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
			nonce := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()).Nonce()
			blocks := map[int64]uuid.UUID{}
			for _, position := range []int64{tip - 2, tip - 1} {
				var block struct {
					ID uuid.UUID `gorm:"column:id"`
				}
				if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
					fixture.blockchainID, position).Scan(&block).Error; err != nil {
					t.Fatal(err)
				}
				blocks[position] = block.ID
			}
			record := func(position int64) {
				if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
					BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: fmt.Sprint(nonce),
					BlockID: blocks[position], BlockPosition: position,
					BlockHash: strings.ToLower(hashes[position].Hex()), ReorgDepth: testReorgDepth,
				}, nonce+1, preparationProviderID, "probe"); err != nil {
					t.Fatalf("record the proof at %d: %v", position, err)
				}
			}
			record(tip - 1)
			if older {
				record(tip - 2)
			}
			// The scanner rewinds one block: the newer proof is now within the depth it names.
			testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned'
				WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, tip)
			testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
				SET next_position = ?, last_block_id = ?, last_block_hash = ?, updated_at = clock_timestamp()
				WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`,
				tip, blocks[tip-1], strings.ToLower(hashes[tip-1].Hex()), fixture.blockchainID)

			_, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID)
			if older {
				if err != nil || actedOnProof(t, fixture.db, fixture.prepared.WithdrawalID) != fmt.Sprintf("%d/8", tip-2) {
					t.Fatalf("the door = %v, want it failed on the older proof at %d", err, tip-2)
				}
				return
			}
			opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "on a proof a rewind left above its depth")
			testutil.RequireRefusal(t, fixture.db.Exec(`
				UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = clock_timestamp()
				 WHERE withdrawal_id = ?`, fixture.prepared.WithdrawalID).Error, "55000",
				"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
				"replace a payout's allocation on a proof a rewind left above its depth")
		})
	}
}

// Each claim asks the proof of a taken nonce for each queued repeat of a failed payout: it reads that payout's own
// transaction by key beside thousands of the network's, on statistics from before them and on none.
func TestATakenNoncesProofReadsOneTransactionByKey(t *testing.T) {
	t.Parallel()
	reconciled := seedReconciliationFixture(t)
	fixture, tip := reconciled.preparationFixture, int64(testReorgDepth+2)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
	keepAnswer(t, fixture, hashes, "7", 2, 9)
	other := testutil.RecordPaymentByHand(t, fixture.db, reconciled.prepared.WithdrawalID, "0x"+strings.Repeat("a", 64), tip+1, 1, 0)
	testutil.MustExec(t, fixture.db, `ANALYZE`)
	testutil.WithTriggersDisabled(t, fixture.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_transactions
			SELECT (jsonb_populate_record(one, jsonb_build_object('id', gen_random_uuid(),
			       'tx_hash', '0x' || encode(sha256(n::text::bytea), 'hex')))).*
			  FROM chain_transactions AS one, generate_series(1, 3000) AS n WHERE one.id = ?`, other)
	})
	for _, statistics := range []string{"from before the transactions", "none"} {
		if statistics == "none" {
			testutil.MustExec(t, fixture.db, clearStatistics)
		}
		if err := fixture.db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "chain_transactions")
			var taken bool
			err := tx.Raw(`SELECT evm_payout_nonce_consumed_elsewhere(?, ?, 7, ?)`, fixture.blockchainID, fixture.signerAddress,
				reconciled.prepared.TxHash).Row().Scan(&taken)
			if read := testutil.RowsRead(t, tx, "chain_transactions") - before; err != nil || !taken || read > 2 {
				t.Errorf("statistics %s: taken %t, %d transactions and index entries read (%v), want true and 2 at most",
					statistics, taken, read, err)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}
