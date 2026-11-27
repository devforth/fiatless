package solanaoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signs as ed25519 does: the same plan, the same bytes.
type planSigner struct{ address string }

func (s planSigner) Address() string { return s.address }

func (s planSigner) Sign(plan TransferPlan) (string, string, error) {
	digest := sha256.Sum256(fmt.Appendf(nil, "%+v", plan))
	return base64.StdEncoding.EncodeToString(digest[:]), base58.Encode(append(digest[:], digest[:]...)), nil
}

// Two payouts alike signed under one blockhash are the same bytes: the second waits, uncharged, never taking the
// first's, and signs its own once the scanner holds a newer block.
func TestTwoPayoutsAlikeUnderABlockhashThatHasNotMovedNeverShareBytes(t *testing.T) {
	f := newFixture(t)
	twin := f.seedWithdrawal(t, f.assetID, 1, destinationPubkey)
	node := &treasuryNode{treasury: fundedTreasury}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, node, planSigner{address: sourcePubkey}, WorkerConfig{
			Owner: "solana-twins", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: time.Minute, FeeLamports: testFee, ProviderID: "solana-rpc",
		})
		if err != nil {
			t.Fatal(err)
		}
		for cycle := 1; cycle <= 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d under one blockhash: %v", cycle, err)
			}
		}
		const state = `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
			(SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`
		if got := f.scalar(t, state, f.withdrawalID); got != "broadcast/1/-/1" {
			t.Fatalf("the first payout is %s, want broadcast/1/-/1", got)
		}
		if got := f.scalar(t, state, twin); got != "queued/0/blockhash_unavailable/0" {
			t.Fatalf("the twin is %s under the blockhash the first signed with, want queued/0/blockhash_unavailable/0",
				got)
		}
		f.advanceScanner(t, scannedHeight+1)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle once the blockhash moved: %v", err)
		}
		if got := f.scalar(t, `SELECT w.status || '/' || w.attempt_count || '/' || (w.tx_hash = first.tx_hash)
			FROM withdrawals AS w, withdrawals AS first WHERE w.id = ? AND first.id = ?`, twin, f.withdrawalID); got !=
			"broadcast/1/false" {
			t.Fatalf("the twin is %s once the blockhash moved, want broadcast/1/false: its own bytes", got)
		}
	})
}

// The window the worker signs under is the scanner's newest block and its own height plus 150.
func TestTheWorkerSignsUnderTheScannersNewestBlock(t *testing.T) {
	f := newFixture(t)
	blockhash := f.advanceScanner(t, scannedHeight+3)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the payout's cycle: %v", err)
		}
	})
	got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' ||
		       (SELECT (signed.protocol_identity ->> 'recent_blockhash') || '@' || intent.signed_at_block_height || '-' ||
		               intent.last_valid_block_height
		          FROM solana_transaction_intents AS intent
		          JOIN signed_transaction_intents AS signed ON signed.id = intent.signed_transaction_intent_id
		         WHERE intent.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
	if want := "broadcast/1/" + blockhash + "@100003-100153"; got != want || node.sent != 1 {
		t.Fatalf("status/attempts/window = %s with %d sends, want %s with one", got, node.sent, want)
	}
}

// Codex R06 (round 30 SOLANA review): a checkpoint that still read healthy after a restart, or during a long block
// read, named a blockhash the cluster may have aged out, and the send spent an attempt on the refusal.
func TestABlockhashFromAStaleScanIsNeverSignedUnder(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp() - interval '16 seconds',
		node_heads_observed_at = clock_timestamp() - interval '16 seconds' WHERE blockchain_id = ?`, f.blockchainID)
	node := &treasuryNode{treasury: fundedTreasury}
	const state = `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		(SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle on a scan 16 s old: %v", err)
		}
		if got := f.scalar(t, state, f.withdrawalID); got != "queued/0/blockhash_unavailable/0" || node.sent != 0 {
			t.Fatalf("on a scan 16 s old the payout is %s with %d sends, want queued/0/blockhash_unavailable/0, "+
				"nothing signed or sent", got, node.sent)
		}
		// The scanner's next step.
		mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
			node_heads_observed_at = clock_timestamp() WHERE blockchain_id = ?`, f.blockchainID)
		f.makeClaimable(t)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle once the scanner stepped: %v", err)
		}
		if got := f.scalar(t, state, f.withdrawalID); got != "broadcast/1/blockhash_unavailable/1" || node.sent != 1 {
			t.Fatalf("once the scanner stepped the payout is %s with %d sends, want broadcast/1 with one intent",
				got, node.sent)
		}
	})
}
