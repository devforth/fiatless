package xrploutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bypasses the allocator to write an intent at a chosen sequence, so the trigger's own rule is tested.
func (f *fixture) signIntentAt(
	t *testing.T, lease Lease, sequence, observedLedger uint32,
) error {
	t.Helper()
	return f.db.Transaction(func(tx *gorm.DB) error {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		intentID := uuid.New()
		raw, err := hex.DecodeString("120000ff")
		if err != nil {
			return err
		}
		digest := sha256.Sum256(raw)
		if err := tx.Exec(`
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id,
				signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes,
				signed_transaction_sha256, serializer, signer_key_reference,
				signer_key_version, signed_by, signed_at
			) VALUES (?, ?, ?, ?, ?, ?, 'xrpl',
				jsonb_build_object('kind', 'xrpl_payment', 'account_sequence', ?::int,
				                   'last_ledger_sequence', ?::int),
				?, ?, ?, 'xrpl-binary-v1', ?, 'local-signer-v1', ?, clock_timestamp())
		`, intentID, lease.WithdrawalID, lease.BlockchainID,
			lease.ChainAssetID, lease.AttemptCount, lease.FencingToken,
			sequence, observedLedger+20,
			NormalizeHash(fmt.Sprintf("%064x", sequence+900)), raw, digest[:],
			"local-chain-signer-binding-v1:"+lease.BlockchainID.String(), lease.Owner,
		).Error; err != nil {
			return err
		}
		return insertXRPLIntent(tx, outbound.Prepared{SignedTransactionIntentID: intentID},
			execution, 12, sequence, observedLedger, observedLedger+20)
	})
}

// Requeues without proof, as a rejected send does.
func (f *fixture) requeue(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		    lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, f.withdrawalID)
}

func (f *fixture) sequences(t *testing.T, withdrawalID uuid.UUID) []int64 {
	t.Helper()
	var found []int64
	if err := f.db.Raw(`
		SELECT account_sequence FROM xrpl_transaction_intents
		 WHERE withdrawal_id = ? ORDER BY account_sequence
	`, withdrawalID).Scan(&found).Error; err != nil {
		t.Fatalf("read the allocated sequences: %v", err)
	}
	return found
}

func TestADifferentSequenceIsRefusedWhileTheOldWindowIsOpen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	f.requeue(t)

	retry := f.claim(t)
	// Ledger 1010 is inside the first intent's window, which closes at 1020.
	err := f.signIntentAt(t, retry.Lease, 8, 1010)
	if err == nil {
		t.Fatal("a second sequence was accepted while the first could still be included")
	}
	assertPostgresRefusal(t, err, "55000", "still open")
}

// A load-balanced rippled pool can report a ledger this deployment has not ingested yet.
func TestADifferentSequenceIsRefusedUntilThisDeploymentHasReadPastTheWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	f.requeue(t)

	retry := f.claim(t)
	// The node claims 1030, past the window (1020), while ingestion has read nothing near it.
	err := f.signIntentAt(t, retry.Lease, 8, 1030)
	if err == nil {
		t.Fatal("a second sequence was admitted on a node's word alone")
	}
	assertPostgresRefusal(t, err, "55000",
		"still open as far as this deployment has ingested")
}

func TestARetryReusesItsOwnLiveSequenceWhateverTheNodeSays(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	first, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	f.requeue(t)

	retry := f.claim(t)
	second, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(11, 1005))
	if err != nil {
		t.Fatalf("the retry was refused instead of reusing its own sequence: %v", err)
	}
	if second.AccountSequence != first.AccountSequence {
		t.Fatalf("retry signed sequence %d, want the live %d — a new sequence is a "+
			"second includable transaction for one obligation",
			second.AccountSequence, first.AccountSequence)
	}
	if second.TxHash == first.TxHash {
		t.Fatal("the retry reused the whole transaction, not just the sequence")
	}
}

func TestTwoWithdrawalsNeverShareOneSequence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	second := f.seedWithdrawal(t)

	first := f.claim(t)
	firstPrepared, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare the first withdrawal: %v", err)
	}
	// The node has not seen the first transaction included, so it still answers 7.
	secondLease := f.claim(t)
	if secondLease.Lease.WithdrawalID != second {
		t.Fatalf("claimed %v, want the second withdrawal %v",
			secondLease.Lease.WithdrawalID, second)
	}
	secondPrepared, err := f.store.PrepareSignedTransaction(
		context.Background(), secondLease.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare the second withdrawal: %v", err)
	}
	if firstPrepared.AccountSequence != 7 {
		t.Fatalf("first withdrawal signed sequence %d, want the account's 7",
			firstPrepared.AccountSequence)
	}
	if secondPrepared.AccountSequence != 8 {
		t.Fatalf("second withdrawal signed sequence %d, want 8 — one sequence "+
			"admits one transaction, so sharing it strands whichever loses",
			secondPrepared.AccountSequence)
	}
}

// Proves only that concurrent signings get different sequences: the shared account's row lock
// serializes them anyway, so this would still pass with lockSequenceLane deleted.
func TestConcurrentSigningsContendForOneSequence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.seedWithdrawal(t)

	leases := []Lease{f.claim(t).Lease, f.claim(t).Lease}
	prepared := make([]PreparedTransaction, len(leases))
	failures := make([]error, len(leases))
	start := make(chan struct{})
	var group sync.WaitGroup
	for index, lease := range leases {
		group.Add(1)
		go func(index int, lease Lease) {
			defer group.Done()
			<-start
			// A signer per goroutine: the fake's scratch state is not goroutine-safe.
			signer := &fakeSigner{address: treasuryAddress, seq: index * 100}
			prepared[index], failures[index] = f.store.PrepareSignedTransaction(
				context.Background(), lease, signer, f.request(7, 1000))
		}(index, lease)
	}
	close(start)
	group.Wait()

	for index, err := range failures {
		if err != nil {
			t.Fatalf("concurrent signing %d: %v", index, err)
		}
	}
	if prepared[0].AccountSequence == prepared[1].AccountSequence {
		t.Fatalf("both replicas signed sequence %d; one of those transactions "+
			"can never be included", prepared[0].AccountSequence)
	}
	for index, lease := range leases {
		if got := f.sequences(t, lease.WithdrawalID); len(got) != 1 {
			t.Fatalf("withdrawal %d holds %v sequences, want exactly one", index, got)
		}
	}
}

func TestAnAllocationSkipsOnlySequencesThatAreStillLive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	neighbour := f.seedWithdrawal(t)

	first := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("prepare the neighbour: %v", err)
	}
	if first.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("claimed %v first, want %v", first.Lease.WithdrawalID, f.withdrawalID)
	}
	// The neighbour's window (1020) is ingested past with no hash on chain: 7 was never consumed.
	f.ingestThrough(t, 1020)

	second := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), second.Lease, f.signer, f.request(7, 1021))
	if err != nil {
		t.Fatalf("prepare after a proven non-send: %v", err)
	}
	if second.Lease.WithdrawalID != neighbour {
		t.Fatalf("claimed %v second, want %v", second.Lease.WithdrawalID, neighbour)
	}
	if prepared.AccountSequence != 7 {
		t.Fatalf("signed sequence %d, want the account's own 7 — a dead intent "+
			"consumed nothing", prepared.AccountSequence)
	}
}

func TestAnAllocationHoldsALandedNeighbourTheNodeHasNotCaughtUpTo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	neighbour := f.seedWithdrawal(t)

	first := f.claim(t)
	landed, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare the neighbour: %v", err)
	}
	f.observeInclusion(t, landed.TxHash, landed.FeeDrops)
	f.ingestThrough(t, 1020)

	second := f.claim(t)
	if second.Lease.WithdrawalID != neighbour {
		t.Fatalf("claimed %v second, want %v", second.Lease.WithdrawalID, neighbour)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), second.Lease, f.signer, f.request(7, 1021))
	if err != nil {
		t.Fatalf("prepare beside a landed neighbour: %v", err)
	}
	if prepared.AccountSequence != 8 {
		t.Fatalf("signed sequence %d, want 8 — sequence 7 is on chain, however "+
			"far behind the node is", prepared.AccountSequence)
	}
}

// Deliberately no Go-side refusal: the trigger names the reason, and a second copy would drift.
func TestALandedTransactionLeavesTheRefusalToTheDatabase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	f.requeue(t)
	f.ingestThrough(t, 1021)

	retry := f.claim(t)
	_, err = f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1021))
	if err == nil {
		t.Fatal("a second signing was admitted over a transaction already on chain")
	}
	assertPostgresRefusal(t, err, "55000", "is on chain")
}

func TestTheSequenceLaneKeyNeverChanges(t *testing.T) {
	t.Parallel()
	network := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	got := sequenceLaneKey(network, treasuryAddress)
	want := "xrpl-outbound-sequence:11111111-2222-3333-4444-555555555555:" + treasuryAddress
	if got != want {
		t.Fatalf("sequence lane key = %q, want %q", got, want)
	}
	if got == strings.ToLower(got) {
		t.Fatalf("key %q was folded; XRPL addresses are case significant, so a "+
			"folded key is a different mutex from the address it names", got)
	}
}
