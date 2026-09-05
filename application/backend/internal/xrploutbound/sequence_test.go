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

// signIntentAt writes a signed intent at a sequence the LANE ITSELF would never
// choose: the rows the lane's prepare writes, without the holds and the attempt
// around them.
//
// The allocator now makes a conflicting sequence unreachable from Go, which is
// the point of it — but the rule that made it necessary lives in migration 44
// and must still be proven to be there. So these tests reach past the allocator
// and ask the database directly, exactly as an operator with a psql prompt or a
// future second writer would.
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
				id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
				signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes,
				signed_transaction_sha256, serializer, signer_key_reference,
				signer_key_version, signed_by, signed_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'xrpl',
				jsonb_build_object('kind', 'xrpl_payment', 'account_sequence', ?::int,
				                   'last_ledger_sequence', ?::int),
				?, ?, ?, 'xrpl-binary-v1', ?, 'local-signer-v1', ?, clock_timestamp())
		`, intentID, lease.WithdrawalID, lease.ProjectID, lease.BlockchainID,
			lease.ChainAssetID, lease.AttemptCount, lease.FencingToken,
			sequence, observedLedger+20,
			NormalizeHash(fmt.Sprintf("%064x", sequence+900)), raw, digest[:],
			"local-chain-signer-binding-v1:"+lease.BlockchainID.String(), lease.Owner,
		).Error; err != nil {
			return err
		}
		return insertXRPLIntent(tx, outbound.Prepared{SignedTransactionIntentID: intentID},
			execution, SigningRequest{
				Account:  AccountState{Sequence: sequence, ValidatedLedger: observedLedger},
				FeeDrops: 12,
			}, sequence, observedLedger+20)
	})
}

// requeue returns the withdrawal to the queue without any proof, the way a
// rejected send does, so a second claim can be taken in the same test.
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

// TestADifferentSequenceIsRefusedWhileTheOldWindowIsOpen is the protection that
// makes the requeue-immediately design safe.
//
// If the first transaction DID land, account_info returns a higher sequence and
// a retry that believed it would carry a different one — two independently
// includable transactions for one obligation. Migration 44 refuses that until
// the old window has closed.
func TestADifferentSequenceIsRefusedWhileTheOldWindowIsOpen(t *testing.T) {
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

// TestADifferentSequenceIsRefusedUntilThisDeploymentHasRead PAST the window.
//
// The window test used to be `previous.last_ledger_sequence >= signed_at_ledger`
// — a comparison against a ledger index the WORKER read from a node. A
// load-balanced rippled pool can answer from a node ahead of the one that
// accepted the first submit, so the worker can believe the window closed while
// this deployment's own scanner has not read those ledgers yet, and the landed
// transaction is therefore not in chain_transactions either. Both halves of the
// old rule pass and a second sequence is admitted: a double pay.
//
// The rule now asks the question only this deployment can answer honestly —
// have WE ingested past it — which is the same proof the recovery loop uses.
func TestADifferentSequenceIsRefusedUntilThisDeploymentHasReadPastTheWindow(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	f.requeue(t)

	retry := f.claim(t)
	// The node claims ledger 1030 — past the first intent's window, which closes
	// at 1020 — while the canonical checkpoint has read nothing near it.
	err := f.signIntentAt(t, retry.Lease, 8, 1030)
	if err == nil {
		t.Fatal("a second sequence was admitted on a node's word alone")
	}
	assertPostgresRefusal(t, err, "55000",
		"still open as far as this deployment has ingested")
}

// TestARetryReusesItsOwnLiveSequenceWhateverTheNodeSays is the other side of
// that rule: the lane must never PUT ITSELF in the refused position.
//
// A node that has seen a neighbouring withdrawal's transaction reports a higher
// sequence. Signing at it while this withdrawal's own window is open would be
// refused — correctly — and the withdrawal would burn every attempt it has
// against a rule it can never satisfy. So the retry reuses the sequence it
// already signed, which is mutually exclusive with it on chain and therefore
// free.
func TestARetryReusesItsOwnLiveSequenceWhateverTheNodeSays(t *testing.T) {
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

// TestTwoWithdrawalsNeverShareOneSequence is defect P0.10's third half.
//
// account_info reports what the CHAIN has consumed. A signed transaction that
// has not been included yet has consumed nothing, so two withdrawals signed
// seconds apart read the same number from the same honest node. Both sign it,
// the chain takes one, and the loser cannot even retry: its own window is open,
// so migration 44 refuses it any other sequence until that window closes.
//
// The allocator is therefore not an optimisation. It is what keeps the second
// withdrawal signable at all.
func TestTwoWithdrawalsNeverShareOneSequence(t *testing.T) {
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

// TestConcurrentSigningsContendForOneSequence is the same defect from two
// replicas rather than two withdrawals in sequence. Read-then-insert is not
// atomic under READ COMMITTED; the advisory lock is what makes it so.
//
// # Why the two withdrawals belong to DIFFERENT projects
//
// Signing locks the project's asset account FOR UPDATE to take its holds, and
// two withdrawals of one project therefore serialize on that row whether or not
// anything else serializes them. That row lock is not the guard being tested and
// it is not available in general: one treasury account funds every project on
// the network, so two projects paying out at once share the sequence and share
// no row at all. Same-project fixtures would make this test pass against a lane
// with no serialization whatsoever.
func TestConcurrentSigningsContendForOneSequence(t *testing.T) {
	f := newFixture(t)
	neighbour := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO projects (id, slug, name)
		VALUES (?, ?, 'XRPL sequence contention project')`,
		neighbour, "xrpl-sequence-"+neighbour.String())
	f.seedAccount(t, neighbour)
	f.seedWithdrawalFor(t, neighbour)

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
			// A signer per goroutine: the treasury key is shared, the scratch
			// state in the fake is not.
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

// TestAnAllocationSkipsOnlySequencesThatAreStillLive.
//
// A neighbour whose window closed with nothing on chain consumed nothing, so its
// sequence is the account's again. Stepping over it would sign into a gap the
// account has not reached, and rippled holds such a transaction in its queue
// until the hole ahead of it is filled — which nothing will ever do.
func TestAnAllocationSkipsOnlySequencesThatAreStillLive(t *testing.T) {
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
	// The neighbour's window closes at 1020 and this deployment has read past it
	// with nothing carrying its hash: sequence 7 was never consumed.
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

// TestAnAllocationHoldsALandedNeighbourTheNodeHasNotCaughtUpTo.
//
// The neighbour's transaction is on this deployment's ingested chain, its window
// has closed, and a lagging node still reports the sequence it consumed. That
// sequence is gone whatever the node says: signing it again is refused by the
// network and parks the withdrawal for a whole window for nothing.
func TestAnAllocationHoldsALandedNeighbourTheNodeHasNotCaughtUpTo(t *testing.T) {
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

// TestALandedTransactionLeavesTheRefusalToTheDatabase.
//
// When one of this withdrawal's own transactions is on chain, the allocator
// deliberately does NOT reuse its sequence: it passes the node's answer through
// so migration 44 sees a second sequence over a landed transaction and refuses
// the signing with the reason an operator needs. A Go-side refusal here would be
// a weaker second copy of that rule, and the two would drift.
func TestALandedTransactionLeavesTheRefusalToTheDatabase(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	f.requeue(t)

	retry := f.claim(t)
	// The account has moved on, exactly as it does after an inclusion.
	_, err = f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1021))
	if err == nil {
		t.Fatal("a second signing was admitted over a transaction already on chain")
	}
	assertPostgresRefusal(t, err, "55000", "is on chain")
}

// TestTheSequenceLaneKeyNeverChanges pins the advisory key's spelling.
//
// An advisory-lock key is a promise between replicas. Changing it during a
// rolling deploy puts old and new replicas on two different mutexes and
// unserializes exactly what the lock exists to serialize — silently, and only
// under load. The literal is therefore asserted, not merely used, so that
// editing it is a decision rather than a refactor.
func TestTheSequenceLaneKeyNeverChanges(t *testing.T) {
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
