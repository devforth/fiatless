package repositories_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const preparationProviderID = "preparation-test-provider"

// sweepFixtureWalletSigner derives the deterministic key that controls a
// fixture deposit wallet. Fixture wallet addresses are generated from this key
// so a signing test can produce a real signature for the frozen source
// address; production keys never come from this path.
// sweepFixtureWalletSigner derives the deterministic key behind one fixture
// wallet.
//
// INDEX 0 IS THE TREASURY and is deliberately derived from a seed that does NOT
// include the wallet meta. Every fixture blockchain shares one treasury address,
// exactly as the old hardcoded sweepTreasuryAddress constant did -- the
// difference is that this one has a private key, so a gas top-up leg (which the
// treasury signs) can actually be signed in a test. Without that, the entire
// two-leg ERC-20 and TRC-20 accounting paths were unprovable end to end.
//
// Indexes 1 and up are deposit wallets and stay meta-scoped, so two fixtures on
// different blockchains cannot collide on an address.
func sweepFixtureWalletSigner(
	t *testing.T,
	metaID uuid.UUID,
	index uint32,
) *ethwallet.EthereumWallet {
	t.Helper()
	if index == 0 {
		return sweepFixtureTreasurySigner(t)
	}
	return sweepFixtureKey(t, fmt.Sprintf(
		"fiatless-sweep-fixture-wallet:%s:%d", metaID, index,
	))
}

// sweepFixtureTreasurySigner is the one key every fixture treasury uses.
func sweepFixtureTreasurySigner(t *testing.T) *ethwallet.EthereumWallet {
	t.Helper()
	return sweepFixtureKey(t, "fiatless-sweep-fixture-treasury:v1")
}

func sweepFixtureKey(t *testing.T, label string) *ethwallet.EthereumWallet {
	t.Helper()
	seed := sha256.Sum256([]byte(label))
	privateKey, err := crypto.ToECDSA(seed[:])
	if err != nil {
		t.Fatalf("derive sweep fixture key %q: %v", label, err)
	}
	return ethwallet.NewEthereumWallet(privateKey, nil)
}

// sweepFixtureSignerForWallet re-derives the signer for an already persisted
// fixture wallet row.
func sweepFixtureSignerForWallet(
	t *testing.T,
	db *gorm.DB,
	walletID uuid.UUID,
) *ethwallet.EthereumWallet {
	t.Helper()
	var row struct {
		MetaID uuid.UUID `gorm:"column:meta_id"`
		Index  uint32    `gorm:"column:index"`
	}
	if err := db.Raw(
		`SELECT meta_id, "index" FROM wallets WHERE id = ?`, walletID,
	).Scan(&row).Error; err != nil {
		t.Fatalf("load fixture wallet derivation inputs: %v", err)
	}
	return sweepFixtureWalletSigner(t, row.MetaID, row.Index)
}

type preparationResolver struct {
	signer       *ethwallet.EthereumWallet
	err          error
	calls        int
	lastIdentity evmsweep.SourceSignerIdentity
}

func (resolver *preparationResolver) ResolveSourceSigner(
	_ context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	resolver.calls++
	resolver.lastIdentity = identity
	if resolver.err != nil {
		return evmsweep.ResolvedSourceSigner{}, resolver.err
	}
	return evmsweep.NewResolvedSourceSigner(
		resolver.signer, "local://fiatless-test/evm/sweep", "version-1",
	)
}

type preparedFixture struct {
	sweepReservationNativeFixture
	store    *evmsweep.ExecutionStore
	resolver *preparationResolver
	lease    evmsweep.PreparationLease
	owner    string
}

// newPreparedNativeFixture drives the real path up to a leased preparation: a
// planned session with a reserved item, an active fee hold, one immutable
// native transfer plan, and a fenced signing lease.
func newPreparedNativeFixture(t *testing.T) preparedFixture {
	t.Helper()
	fixture := newSweepReservationNativeFixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve native sweep item: %v", err)
	}
	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatalf("build execution store: %v", err)
	}
	owner := "preparation-worker-1"
	lease, err := store.ClaimPreparation(
		t.Context(), owner, time.Minute, []uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim preparation: %v", err)
	}
	if lease.SourceAddress != strings.ToLower(*fixture.wallet.Address) ||
		lease.PlanID != fixture.plan.ID || lease.FencingToken <= 0 {
		t.Fatalf("unexpected preparation lease: %+v", lease)
	}
	return preparedFixture{
		sweepReservationNativeFixture: fixture,
		store:                         store,
		resolver:                      resolver,
		lease:                         *lease,
		owner:                         owner,
	}
}

func nativeNonceObservation(
	t *testing.T,
	db *gorm.DB,
	lease evmsweep.PreparationLease,
	pending uint64,
) evmsweep.PendingNonceObservation {
	t.Helper()
	var row struct {
		BlockchainID           uuid.UUID `gorm:"column:blockchain_id"`
		EIP155ChainID          int64     `gorm:"column:eip155_chain_id"`
		SourceAddress          string    `gorm:"column:source_address"`
		CheckpointID           uuid.UUID `gorm:"column:checkpoint_id"`
		CheckpointVersion      int64     `gorm:"column:checkpoint_version"`
		ReferenceBlockID       uuid.UUID `gorm:"column:reference_block_id"`
		ReferenceBlockPosition int64     `gorm:"column:reference_block_position"`
		ReferenceBlockHash     string    `gorm:"column:reference_block_hash"`
		ObservedAt             time.Time `gorm:"column:observed_at"`
	}
	result := db.Raw(`
		SELECT evidence.*, clock_timestamp() AS observed_at
		  FROM (
		        SELECT observation.blockchain_id,
		               observation.eip155_chain_id,
		               observation.source_address,
		               observation.checkpoint_id,
		               observation.checkpoint_version,
		               observation.block_id AS reference_block_id,
		               observation.block_position AS reference_block_position,
		               observation.block_hash AS reference_block_hash
		          FROM evm_sweep_native_plans AS plan
		          JOIN evm_sweep_balance_observations AS observation
		            ON observation.id = plan.balance_observation_id
		         WHERE plan.id = ?
		        UNION ALL
		        SELECT observation.blockchain_id,
		               observation.eip155_chain_id,
		               observation.source_address,
		               observation.checkpoint_id,
		               observation.checkpoint_version,
		               observation.block_id AS reference_block_id,
		               observation.block_position AS reference_block_position,
		               observation.block_hash AS reference_block_hash
		          FROM evm_sweep_erc20_plans AS plan
		          JOIN evm_sweep_erc20_balance_observations AS observation
		            ON observation.id = plan.erc20_balance_observation_id
		         WHERE plan.id = ?
		       ) AS evidence
	`, lease.PlanID, lease.PlanID).Scan(&row)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf(
			"load pending nonce observation authority: rows=%d error=%v",
			result.RowsAffected,
			result.Error,
		)
	}
	return evmsweep.PendingNonceObservation{
		PendingNonce:           pending,
		BlockchainID:           row.BlockchainID,
		EIP155ChainID:          row.EIP155ChainID,
		SourceAddress:          row.SourceAddress,
		CheckpointID:           row.CheckpointID,
		CheckpointVersion:      row.CheckpointVersion,
		ReferenceBlockID:       row.ReferenceBlockID,
		ReferenceBlockPosition: row.ReferenceBlockPosition,
		ReferenceBlockHash:     row.ReferenceBlockHash,
		ObservedAt:             row.ObservedAt.UTC(),
		ProviderID:             preparationProviderID,
		// A chain whose base fee is zero admits every ceiling; the ceiling
		// tests set their own.
		HeadBaseFeeAtomic: big.NewInt(0),
	}
}

// TestEVMSweepPrepareSignedAttemptPersistsSignedEvidenceWithoutSending proves
// the money-safety invariant: nonce ownership, exact signed bytes, and a
// started attempt all commit before any send could occur.
func TestEVMSweepPrepareSignedAttemptPersistsSignedEvidenceWithoutSending(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	attempt, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}
	if attempt.Nonce != 0 || attempt.AttemptNumber != 1 ||
		attempt.ExecutionFencingToken != fixture.lease.FencingToken ||
		attempt.AllocationFencingToken <= 0 ||
		attempt.ProviderID != preparationProviderID ||
		attempt.SignerKeyReference != "local://fiatless-test/evm/sweep" ||
		attempt.SignerKeyVersion != "version-1" ||
		attempt.BroadcastStartedAt.Before(attempt.SignedAt) {
		t.Fatalf("unexpected prepared attempt: %s", attempt)
	}
	if fixture.resolver.calls != 1 {
		t.Fatalf("resolver calls = %d, want 1", fixture.resolver.calls)
	}
	if fixture.resolver.lastIdentity.SourceAddress != fixture.lease.SourceAddress ||
		fixture.resolver.lastIdentity.DerivationPath != fixture.item.DerivationPath ||
		// The plan must carry a fence and the identity handed to the signer must
		// equal it. A nil plan fence is a Tron plan that reached the EVM signing
		// path, which persistedNativeRequest refuses.
		fixture.plan.EIP155ChainID == nil ||
		fixture.resolver.lastIdentity.EIP155ChainID != *fixture.plan.EIP155ChainID ||
		fixture.resolver.lastIdentity.CoinType != 60 {
		t.Fatalf("resolver identity = %+v", fixture.resolver.lastIdentity)
	}

	// The persisted bytes must be the exact transaction the immutable plan
	// describes, signed with the database-allocated nonce.
	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatalf("decode persisted signed transaction: %v", err)
	}
	wantAmount := fixture.plan.AmountAtomic.Coefficient()
	if signed.Nonce() != 0 ||
		signed.To() == nil ||
		strings.ToLower(signed.To().Hex()) != fixture.plan.DestinationAddress ||
		signed.Value().Cmp(wantAmount) != 0 ||
		signed.Gas() != uint64(fixture.plan.GasLimit) ||
		// Safe to dereference: the assertion block at the top of this test
		// t.Fatalf()s on a nil plan fence, which ends the test before this
		// line is reached.
		signed.ChainId().Cmp(big.NewInt(*fixture.plan.EIP155ChainID)) != 0 ||
		len(signed.Data()) != 0 {
		t.Fatalf("unexpected signed transaction: nonce=%d to=%v value=%s gas=%d chain=%s",
			signed.Nonce(), signed.To(), signed.Value(), signed.Gas(), signed.ChainId())
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil {
		t.Fatalf("recover signed sender: %v", err)
	}
	if strings.ToLower(sender.Hex()) != fixture.lease.SourceAddress {
		t.Fatalf("recovered sender = %s, want %s", sender.Hex(), fixture.lease.SourceAddress)
	}
	if digest := sha256.Sum256(attempt.SignedTransactionBytes()); digest != attempt.SignedTransactionSHA256 {
		t.Fatal("persisted sha256 does not cover the persisted bytes")
	}

	assertPreparedDurableEvidence(t, fixture, *attempt)
}

func TestEVMSweepPrepareSignedAttemptRejectsUnboundNonceObservation(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	valid := nativeNonceObservation(t, fixture.db, fixture.lease, 0)
	tests := []struct {
		name   string
		mutate func(*evmsweep.PendingNonceObservation)
	}{
		{name: "blockchain", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.BlockchainID = uuid.New()
		}},
		{name: "EIP-155 chain", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.EIP155ChainID++
		}},
		{name: "source", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.SourceAddress = sweepTreasuryAddress
		}},
		{name: "checkpoint", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.CheckpointID = uuid.New()
		}},
		{name: "checkpoint version", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.CheckpointVersion++
		}},
		{name: "reference block", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.ReferenceBlockID = uuid.New()
		}},
		{name: "reference position", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.ReferenceBlockPosition++
		}},
		{name: "reference hash", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.ReferenceBlockHash = "0x" + strings.Repeat("2", 64)
		}},
		{name: "before lease", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.ObservedAt = fixture.lease.AcquiredAt.Add(-time.Microsecond)
		}},
		{name: "future", mutate: func(value *evmsweep.PendingNonceObservation) {
			value.ObservedAt = time.Now().UTC().Add(time.Hour)
		}},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			observation := valid
			testCase.mutate(&observation)
			attempt, err := fixture.store.PrepareSignedAttempt(
				t.Context(),
				fixture.lease,
				observation,
			)
			if attempt != nil || !errors.Is(err, evmsweep.ErrExecutionConflict) {
				t.Fatalf("PrepareSignedAttempt() = %+v, %v", attempt, err)
			}
			var allocations int64
			if err := fixture.db.Table("evm_sweep_nonce_allocations").
				Where("evm_sweep_leg_execution_id = ?", fixture.lease.ExecutionID).
				Count(&allocations).Error; err != nil {
				t.Fatal(err)
			}
			if allocations != 0 {
				t.Fatalf("rejected observation persisted %d allocations", allocations)
			}
		})
	}
}

func assertPreparedDurableEvidence(
	t *testing.T,
	fixture preparedFixture,
	attempt evmsweep.PreparedSweepAttempt,
) {
	t.Helper()

	var allocation struct {
		ID                        uuid.UUID  `gorm:"column:id"`
		Status                    string     `gorm:"column:status"`
		Nonce                     string     `gorm:"column:nonce"`
		Generation                int64      `gorm:"column:generation"`
		Address                   string     `gorm:"column:address"`
		SignedAt                  *time.Time `gorm:"column:signed_at"`
		BroadcastAt               *time.Time `gorm:"column:broadcast_at"`
		TerminalAt                *time.Time `gorm:"column:terminal_at"`
		NonceStateID              uuid.UUID  `gorm:"column:nonce_state_id"`
		MetadataBlockchainID      string     `gorm:"column:metadata_blockchain_id"`
		MetadataEIP155ChainID     string     `gorm:"column:metadata_eip155_chain_id"`
		MetadataSourceAddress     string     `gorm:"column:metadata_source_address"`
		MetadataCheckpointID      string     `gorm:"column:metadata_checkpoint_id"`
		MetadataCheckpointVersion string     `gorm:"column:metadata_checkpoint_version"`
		MetadataReferenceBlockID  string     `gorm:"column:metadata_reference_block_id"`
		MetadataReferencePosition string     `gorm:"column:metadata_reference_position"`
		MetadataReferenceHash     string     `gorm:"column:metadata_reference_hash"`
		MetadataObservedAt        string     `gorm:"column:metadata_observed_at"`
	}
	if err := fixture.db.Raw(`
		SELECT id, status, nonce::text AS nonce, generation, address,
		       signed_at, broadcast_at, terminal_at, nonce_state_id,
		       metadata->>'blockchain_id' AS metadata_blockchain_id,
		       metadata->>'eip155_chain_id' AS metadata_eip155_chain_id,
		       metadata->>'source_address' AS metadata_source_address,
		       metadata->>'checkpoint_id' AS metadata_checkpoint_id,
		       metadata->>'checkpoint_version' AS metadata_checkpoint_version,
		       metadata->>'reference_block_id' AS metadata_reference_block_id,
		       metadata->>'reference_block_position' AS metadata_reference_position,
		       metadata->>'reference_block_hash' AS metadata_reference_hash,
		       metadata->>'observed_at' AS metadata_observed_at
		  FROM evm_sweep_nonce_allocations
		 WHERE evm_sweep_leg_execution_id = ?
	`, fixture.lease.ExecutionID).Scan(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if allocation.ID != attempt.NonceAllocationID || allocation.Status != "signed" ||
		allocation.Nonce != "0" || allocation.Generation != 1 ||
		allocation.Address != fixture.lease.SourceAddress ||
		allocation.SignedAt == nil || allocation.BroadcastAt != nil ||
		allocation.TerminalAt != nil ||
		allocation.NonceStateID != attempt.NonceStateID ||
		allocation.MetadataBlockchainID != fixture.asset.BlockchainID.String() ||
		allocation.MetadataEIP155ChainID != "8453" ||
		allocation.MetadataSourceAddress != fixture.lease.SourceAddress ||
		allocation.MetadataCheckpointID != fixture.observation.CheckpointID.String() ||
		allocation.MetadataCheckpointVersion !=
			fmt.Sprint(fixture.observation.CheckpointVersion) ||
		allocation.MetadataReferenceBlockID != fixture.observation.BlockID.String() ||
		allocation.MetadataReferencePosition !=
			fmt.Sprint(fixture.observation.BlockPosition) ||
		allocation.MetadataReferenceHash != fixture.observation.BlockHash ||
		allocation.MetadataObservedAt == "" {
		t.Fatalf("unexpected persisted nonce allocation: %+v", allocation)
	}

	var state struct {
		NextNonce            string `gorm:"column:next_nonce"`
		ObservedPendingNonce string `gorm:"column:observed_pending_nonce"`
		Version              int64  `gorm:"column:version"`
	}
	if err := fixture.db.Raw(`
		SELECT next_nonce::text AS next_nonce,
		       observed_pending_nonce::text AS observed_pending_nonce, version
		  FROM evm_account_nonce_states WHERE id = ?
	`, attempt.NonceStateID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.NextNonce != "1" || state.ObservedPendingNonce != "0" ||
		state.Version != 1 {
		t.Fatalf("unexpected nonce state after allocation: %+v", state)
	}

	var intent struct {
		ID                 uuid.UUID `gorm:"column:id"`
		TxHash             string    `gorm:"column:tx_hash"`
		Serializer         string    `gorm:"column:serializer"`
		Protocol           string    `gorm:"column:protocol"`
		SigningGeneration  int64     `gorm:"column:signing_generation"`
		SignerKeyReference string    `gorm:"column:signer_key_reference"`
		SignedBy           string    `gorm:"column:signed_by"`
		Bytes              []byte    `gorm:"column:signed_transaction_bytes"`
		Digest             []byte    `gorm:"column:signed_transaction_sha256"`
		IdentityNonce      string    `gorm:"column:identity_nonce"`
		IdentityFrom       string    `gorm:"column:identity_from"`
	}
	if err := fixture.db.Raw(`
		SELECT id, tx_hash, serializer, protocol, signing_generation,
		       signer_key_reference, signed_by, signed_transaction_bytes,
		       signed_transaction_sha256,
		       protocol_identity->>'nonce' AS identity_nonce,
		       protocol_identity->>'from_address' AS identity_from
		  FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?
	`, fixture.lease.ExecutionID).Scan(&intent).Error; err != nil {
		t.Fatal(err)
	}
	if intent.ID != attempt.SignedIntentID || intent.TxHash != attempt.TxHash ||
		intent.Serializer != "evm-go-ethereum-binary-v1" ||
		intent.Protocol != "evm" || intent.SigningGeneration != 1 ||
		intent.SignerKeyReference != attempt.SignerKeyReference ||
		intent.SignedBy != fixture.owner ||
		string(intent.Bytes) != string(attempt.SignedTransactionBytes()) ||
		len(intent.Digest) != sha256.Size ||
		intent.IdentityNonce != "0" ||
		intent.IdentityFrom != fixture.lease.SourceAddress {
		t.Fatalf("unexpected persisted signed intent: %+v", intent.ID)
	}

	var attemptRow struct {
		ID                   uuid.UUID  `gorm:"column:id"`
		Status               string     `gorm:"column:status"`
		AttemptNumber        int        `gorm:"column:attempt_number"`
		Provider             string     `gorm:"column:provider"`
		WorkerID             string     `gorm:"column:worker_id"`
		ReconciliationCaseID *uuid.UUID `gorm:"column:reconciliation_case_id"`
		Fence                int64      `gorm:"column:execution_fencing_token"`
	}
	if err := fixture.db.Raw(`
		SELECT id, status, attempt_number, provider, worker_id,
		       reconciliation_case_id, execution_fencing_token
		  FROM evm_sweep_broadcast_attempts
		 WHERE evm_sweep_leg_execution_id = ?
	`, fixture.lease.ExecutionID).Scan(&attemptRow).Error; err != nil {
		t.Fatal(err)
	}
	if attemptRow.ID != attempt.BroadcastAttemptID || attemptRow.Status != "started" ||
		attemptRow.AttemptNumber != 1 || attemptRow.Provider != preparationProviderID ||
		attemptRow.WorkerID != fixture.owner ||
		attemptRow.ReconciliationCaseID != nil ||
		attemptRow.Fence != fixture.lease.FencingToken {
		t.Fatalf("unexpected persisted broadcast attempt: %+v", attemptRow)
	}

	// This release must not send, settle, or consume the hold.
	var executionStatus string
	if err := fixture.db.Raw(
		`SELECT status FROM evm_sweep_leg_executions WHERE id = ?`,
		fixture.lease.ExecutionID,
	).Scan(&executionStatus).Error; err != nil {
		t.Fatal(err)
	}
	var reservationStatus string
	if err := fixture.db.Raw(
		`SELECT status FROM evm_sweep_fee_reservations WHERE id = ?`,
		fixture.reservation.ID,
	).Scan(&reservationStatus).Error; err != nil {
		t.Fatal(err)
	}
	if executionStatus != "signing" || reservationStatus != "active" {
		t.Fatalf("execution/reservation = %q/%q, want signing/active",
			executionStatus, reservationStatus)
	}
	var postings int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM project_asset_postings
		 WHERE project_asset_account_id = ?
		   AND created_at > ?
	`, fixture.account.ID, fixture.lease.AcquiredAt).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if postings != 0 {
		t.Fatalf("preparation created %d ledger postings, want 0", postings)
	}
}

// TestEVMSweepPrepareSignedAttemptReplaysPersistedEvidence proves a retry after
// a lost response never signs a second transaction for the same nonce.
func TestEVMSweepPrepareSignedAttemptReplaysPersistedEvidence(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	first, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("first PrepareSignedAttempt() error = %v", err)
	}
	replay, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("replayed PrepareSignedAttempt() error = %v", err)
	}
	if replay.TxHash != first.TxHash ||
		replay.SignedIntentID != first.SignedIntentID ||
		replay.NonceAllocationID != first.NonceAllocationID ||
		replay.BroadcastAttemptID != first.BroadcastAttemptID ||
		replay.Nonce != first.Nonce ||
		replay.SignedTransactionSHA256 != first.SignedTransactionSHA256 ||
		string(replay.SignedTransactionBytes()) != string(first.SignedTransactionBytes()) {
		t.Fatal("replay returned different signed evidence")
	}
	if fixture.resolver.calls != 1 {
		t.Fatalf("resolver calls = %d, want 1 (replay must not re-sign)", fixture.resolver.calls)
	}
	for table, want := range map[string]int64{
		"evm_sweep_nonce_allocations":          1,
		"evm_sweep_signed_transaction_intents": 1,
		"evm_sweep_broadcast_attempts":         1,
	} {
		var count int64
		if err := fixture.db.Raw(fmt.Sprintf(
			`SELECT count(*) FROM %s WHERE evm_sweep_leg_execution_id = ?`, table,
		), fixture.lease.ExecutionID).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("%s rows = %d, want %d", table, count, want)
		}
	}
	// The nonce cursor advanced exactly once across both calls.
	var nextNonce string
	if err := fixture.db.Raw(
		`SELECT next_nonce::text FROM evm_account_nonce_states WHERE id = ?`,
		first.NonceStateID,
	).Scan(&nextNonce).Error; err != nil {
		t.Fatal(err)
	}
	if nextNonce != "1" {
		t.Fatalf("next_nonce = %s, want 1", nextNonce)
	}
}

// TestEVMSweepPrepareSignedAttemptRejectsStaleFenceAndOwner proves a replica
// that lost its lease cannot produce signed evidence.
func TestEVMSweepPrepareSignedAttemptRejectsStaleFenceAndOwner(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*evmsweep.PreparationLease)
	}{
		{name: "stale fence", mutate: func(lease *evmsweep.PreparationLease) {
			lease.FencingToken++
		}},
		{name: "foreign owner", mutate: func(lease *evmsweep.PreparationLease) {
			lease.Owner = "preparation-worker-2"
		}},
		{name: "foreign execution", mutate: func(lease *evmsweep.PreparationLease) {
			lease.ExecutionID = uuid.New()
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPreparedNativeFixture(t)
			lease := fixture.lease
			test.mutate(&lease)

			_, err := fixture.store.PrepareSignedAttempt(
				t.Context(), lease,
				nativeNonceObservation(t, fixture.db, lease, 0),
			)
			if !errors.Is(err, evmsweep.ErrExecutionLeaseLost) &&
				!errors.Is(err, evmsweep.ErrExecutionConflict) {
				t.Fatalf("PrepareSignedAttempt() error = %v", err)
			}
			if fixture.resolver.calls != 0 {
				t.Fatalf("resolver calls = %d, want 0", fixture.resolver.calls)
			}
			for _, table := range []string{
				"evm_sweep_nonce_allocations",
				"evm_sweep_signed_transaction_intents",
				"evm_sweep_broadcast_attempts",
			} {
				var count int64
				if err := fixture.db.Raw(fmt.Sprintf(
					`SELECT count(*) FROM %s`, table,
				)).Scan(&count).Error; err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Fatalf("%s rows = %d, want 0", table, count)
				}
			}
		})
	}
}

// TestEVMSweepPrepareSignedAttemptPinsSignedExecution proves signed evidence
// cannot be discarded: the execution is no longer reclaimable even after its
// lease expires, so no second nonce can be signed for the same plan.
func TestEVMSweepPrepareSignedAttemptPinsSignedExecution(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}

	// Once bytes are signed the database refuses to hand the leg to another
	// worker or to terminalize it, so no second nonce can ever be signed for
	// this plan. (An expires_at rollback is deliberately not asserted here: it
	// is rejected on any row by ck_evm_sweep_leg_executions_lease, so it could
	// not distinguish the signed-evidence guard.)
	for name, err := range map[string]error{
		"reassign owner": fixture.db.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET lease_owner = 'preparation-worker-2',
			       updated_at = clock_timestamp()
			 WHERE id = ?
		`, fixture.lease.ExecutionID).Error,
		"cancel": fixture.db.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'cancelled', cancelled_by = 'operator',
			       cancel_reason_code = 'manual', cancelled_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?
		`, fixture.lease.ExecutionID).Error,
	} {
		if postgresCode(err) != "55000" {
			t.Fatalf("%s after signing: error = %v, want SQLSTATE 55000", name, err)
		}
	}

	_, err := fixture.store.ClaimPreparation(
		t.Context(), "preparation-worker-2", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if !errors.Is(err, evmsweep.ErrNoPreparation) {
		t.Fatalf("ClaimPreparation() after signing error = %v, want ErrNoPreparation", err)
	}
	var intents int64
	if err := fixture.db.Raw(
		`SELECT count(*) FROM evm_sweep_signed_transaction_intents`,
	).Scan(&intents).Error; err != nil {
		t.Fatal(err)
	}
	if intents != 1 {
		t.Fatalf("signed intents = %d, want exactly 1", intents)
	}
}

// TestEVMSweepClaimPreparationRunsTheGasTopUpBeforeTheTokenLeg proves the order
// a two-leg plan must run in, and that the ordering is not merely a preference.
//
// The token transfer spends the gas the top-up delivers. Signing it first sends
// a transaction the deposit wallet cannot pay for: it reverts, the fee is spent,
// and nothing is swept. So the first claim must yield the top-up, and the token
// leg must stay unclaimable until that top-up has actually settled.
func TestEVMSweepClaimPreparationRunsTheGasTopUpBeforeTheTokenLeg(t *testing.T) {
	fixture := newSweepReservationERC20Fixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve ERC-20 sweep item: %v", err)
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), &preparationResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}

	lease, err := store.ClaimPreparation(
		t.Context(), "topup-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("ClaimPreparation() error = %v", err)
	}
	// The treasury funds the deposit wallet, so this leg runs in the opposite
	// direction to every other: its signer is the treasury.
	if lease.Kind != "gas_top_up" || lease.LegOrdinal != 0 ||
		lease.SourceAddress != sweepTreasuryAddress {
		t.Fatalf("first claim = %+v, want the gas top-up signed by the treasury", lease)
	}

	// Only the top-up exists. Nothing has been signed for the token leg.
	var executions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_leg_executions WHERE kind = 'token_transfer'
	`).Scan(&executions).Error; err != nil {
		t.Fatal(err)
	}
	if executions != 0 {
		t.Fatalf("token transfer executions = %d, want 0 before the top-up settles", executions)
	}

	// A second claim cannot skip ahead to the token leg while the top-up is
	// merely leased. The top-up's own lease is what holds it.
	if _, err := store.ClaimPreparation(
		t.Context(), "other-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPreparation) &&
		!errors.Is(err, evmsweep.ErrExecutionLaneBusy) {
		t.Fatalf("second claim error = %v, want no work or a busy lane", err)
	}
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_leg_executions WHERE kind = 'token_transfer'
	`).Scan(&executions).Error; err != nil {
		t.Fatal(err)
	}
	if executions != 0 {
		t.Fatal("the token transfer was materialized before its top-up settled")
	}
}

// TestEVMSweepPrepareSignedAttemptSignsTheObservedNonce pins the signed nonce to
// the pending-nonce observation. With a zero observation every assertion would
// also hold if the observation were dropped entirely, because a fresh cursor
// bootstraps to zero.
func TestEVMSweepPrepareSignedAttemptSignsTheObservedNonce(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	attempt, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 7),
	)
	if err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}
	if attempt.Nonce != 7 {
		t.Fatalf("allocated nonce = %d, want 7", attempt.Nonce)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatalf("decode signed transaction: %v", err)
	}
	if signed.Nonce() != 7 {
		t.Fatalf("signed nonce = %d, want 7", signed.Nonce())
	}
	var state struct {
		NextNonce            string `gorm:"column:next_nonce"`
		ObservedPendingNonce string `gorm:"column:observed_pending_nonce"`
	}
	if err := fixture.db.Raw(`
		SELECT next_nonce::text AS next_nonce,
		       observed_pending_nonce::text AS observed_pending_nonce
		  FROM evm_account_nonce_states WHERE id = ?
	`, attempt.NonceStateID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.NextNonce != "8" || state.ObservedPendingNonce != "7" {
		t.Fatalf("cursor after allocating 7 = %+v, want next 8 / observed 7", state)
	}
	var identityNonce string
	if err := fixture.db.Raw(`
		SELECT protocol_identity->>'nonce'
		  FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?
	`, fixture.lease.ExecutionID).Scan(&identityNonce).Error; err != nil {
		t.Fatal(err)
	}
	if identityNonce != "7" {
		t.Fatalf("persisted protocol identity nonce = %q, want 7", identityNonce)
	}
}

// TestEVMSweepPrepareSignedAttemptFailsClosedOnNonceDrift proves an out-of-band
// spend from a custody address is never absorbed by advancing the shared cursor.
// Doing so would strand the address forever: the schema refuses to lower
// next_nonce and the signed allocation would keep holding the lane.
func TestEVMSweepPrepareSignedAttemptFailsClosedOnNonceDrift(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if err := fixture.db.Exec(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, observed_block_position, version, metadata
		) VALUES (?, ?, ?, 3, 3, clock_timestamp(), 9000, 0, '{}'::jsonb)
	`, uuid.New(), fixture.asset.BlockchainID, fixture.lease.SourceAddress).
		Error; err != nil {
		t.Fatalf("seed existing nonce cursor: %v", err)
	}

	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 5),
	)
	if !errors.Is(err, evmsweep.ErrExecutionNonceDrift) {
		t.Fatalf("PrepareSignedAttempt() error = %v, want ErrExecutionNonceDrift", err)
	}
	var state struct {
		NextNonce string `gorm:"column:next_nonce"`
		Version   int64  `gorm:"column:version"`
		Position  *int64 `gorm:"column:observed_block_position"`
	}
	if err := fixture.db.Raw(`
		SELECT next_nonce::text AS next_nonce, version, observed_block_position
		  FROM evm_account_nonce_states
		 WHERE blockchain_id = ? AND address = ?
	`, fixture.asset.BlockchainID, fixture.lease.SourceAddress).
		Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.NextNonce != "3" || state.Version != 0 ||
		state.Position == nil || *state.Position != 9000 {
		t.Fatalf("refused drift still mutated the cursor: %+v", state)
	}
	var intents int64
	if err := fixture.db.Raw(
		`SELECT count(*) FROM evm_sweep_signed_transaction_intents`,
	).Scan(&intents).Error; err != nil {
		t.Fatal(err)
	}
	if intents != 0 {
		t.Fatalf("signed intents = %d, want 0", intents)
	}
}

// TestEVMSweepPrepareSignedAttemptPreservesWithdrawalCursorEvidence proves the
// sweep upsert never regresses or erases the forensic evidence a withdrawal
// wrote on the shared cursor row.
func TestEVMSweepPrepareSignedAttemptPreservesWithdrawalCursorEvidence(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if err := fixture.db.Exec(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, observed_block_position, version, metadata
		) VALUES (?, ?, ?, 4, 4, clock_timestamp(), 9000000, 0,
		          '{"provider_id":"withdrawal-provider"}'::jsonb)
	`, uuid.New(), fixture.asset.BlockchainID, fixture.lease.SourceAddress).
		Error; err != nil {
		t.Fatalf("seed withdrawal-written cursor: %v", err)
	}

	// The live reference is older than the withdrawal writer's recorded
	// height. The exact observation remains execution-bound while the shared
	// cursor preserves its higher forensic height.
	observation := nativeNonceObservation(t, fixture.db, fixture.lease, 2)
	attempt, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease, observation,
	)
	if err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}
	if attempt.Nonce != 4 {
		t.Fatalf("allocated nonce = %d, want the durable cursor 4", attempt.Nonce)
	}
	var state struct {
		NextNonce            string `gorm:"column:next_nonce"`
		ObservedPendingNonce string `gorm:"column:observed_pending_nonce"`
		Position             *int64 `gorm:"column:observed_block_position"`
		Provider             string `gorm:"column:provider"`
	}
	if err := fixture.db.Raw(`
		SELECT next_nonce::text AS next_nonce,
		       observed_pending_nonce::text AS observed_pending_nonce,
		       observed_block_position,
		       metadata->>'provider_id' AS provider
		  FROM evm_account_nonce_states WHERE id = ?
	`, attempt.NonceStateID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.NextNonce != "5" || state.ObservedPendingNonce != "4" ||
		state.Position == nil || *state.Position != 9_000_000 ||
		state.Provider != preparationProviderID {
		t.Fatalf("shared cursor evidence regressed: %+v", state)
	}
}

// TestEVMSweepPrepareSignedAttemptAllowsPreSigningReclaim is the positive
// control for the expired-signing reclaim branch: a worker that dies after
// claiming but before signing must not wedge its item.
func TestEVMSweepPrepareSignedAttemptAllowsPreSigningReclaim(t *testing.T) {
	fixture := newSweepReservationNativeFixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve native sweep item: %v", err)
	}
	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatal(err)
	}
	abandoned, err := store.ClaimPreparation(
		t.Context(), "crashed-worker", time.Millisecond,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("initial ClaimPreparation() error = %v", err)
	}
	time.Sleep(60 * time.Millisecond)

	reclaimed, err := store.ClaimPreparation(
		t.Context(), "recovery-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("reclaim after expiry error = %v", err)
	}
	if reclaimed.ExecutionID != abandoned.ExecutionID ||
		reclaimed.FencingToken <= abandoned.FencingToken ||
		reclaimed.AttemptCount != abandoned.AttemptCount+1 {
		t.Fatalf("reclaimed lease = %+v, abandoned = %+v", reclaimed, abandoned)
	}
	if _, err := store.PrepareSignedAttempt(
		t.Context(), *abandoned,
		nativeNonceObservation(t, fixture.db, *abandoned, 0),
	); !errors.Is(err, evmsweep.ErrExecutionLeaseLost) {
		t.Fatalf("stale lease prepare error = %v, want ErrExecutionLeaseLost", err)
	}
	if _, err := store.PrepareSignedAttempt(
		t.Context(), *reclaimed,
		nativeNonceObservation(t, fixture.db, *reclaimed, 0),
	); err != nil {
		t.Fatalf("reclaimed lease prepare error = %v", err)
	}
}

// TestEVMSweepPrepareSignedAttemptRunsAsTheRuntimeRole proves the deployment
// identity can execute the whole path. The runtime holds column grants, not
// table-wide ones, so a statement naming an ungranted column fails here with
// SQLSTATE 42501 while passing as the schema owner. It ran as a separate
// fiatless_sweep_writer role until that role was deleted: nothing could connect
// as it and nothing could assume it, so it proved a privilege boundary that did
// not exist on any deployment.
func TestEVMSweepPrepareSignedAttemptRunsAsTheRuntimeRole(t *testing.T) {
	fixture := newSweepReservationNativeFixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve native sweep item: %v", err)
	}
	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	}

	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresRuntimeRole,
		func(writer *gorm.DB) {
			store, err := evmsweep.NewExecutionStore(
				writer, sweepPolicySet(t, fixture.asset), resolver,
			)
			if err != nil {
				t.Fatalf("build writer execution store: %v", err)
			}
			lease, err := store.ClaimPreparation(
				t.Context(), "writer-worker", time.Minute,
				[]uuid.UUID{fixture.asset.BlockchainID},
			)
			if err != nil {
				t.Fatalf("ClaimPreparation() as sweep writer error = %v", err)
			}
			attempt, err := store.PrepareSignedAttempt(
				t.Context(), *lease,
				nativeNonceObservation(t, writer, *lease, 0),
			)
			if err != nil {
				t.Fatalf("PrepareSignedAttempt() as sweep writer error = %v", err)
			}
			if attempt.Nonce != 0 || attempt.TxHash == "" ||
				attempt.AllocationFencingToken <= 0 {
				t.Fatalf("unexpected writer-prepared attempt: %s", attempt)
			}
		},
	)

	var intents int64
	if err := fixture.db.Raw(
		`SELECT count(*) FROM evm_sweep_signed_transaction_intents`,
	).Scan(&intents).Error; err != nil {
		t.Fatal(err)
	}
	if intents != 1 {
		t.Fatalf("signed intents = %d, want 1", intents)
	}
}

// TestEVMSweepPrepareSignedAttemptRejectsForeignSigner proves a resolver that
// returns a key for another address can never persist signed evidence.
func TestEVMSweepPrepareSignedAttemptRejectsForeignSigner(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	foreignKey, err := crypto.HexToECDSA(strings.Repeat("7", 64))
	if err != nil {
		t.Fatal(err)
	}
	foreign := ethwallet.NewEthereumWallet(foreignKey, nil)
	if strings.EqualFold(foreign.GetAddress().Hex(), fixture.lease.SourceAddress) {
		t.Fatal("foreign signer fixture collides with the source address")
	}
	fixture.resolver.signer = foreign

	_, err = fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if !errors.Is(err, evmsweep.ErrExecutionSigning) {
		t.Fatalf("PrepareSignedAttempt() error = %v, want ErrExecutionSigning", err)
	}
	var intents int64
	if err := fixture.db.Raw(
		`SELECT count(*) FROM evm_sweep_signed_transaction_intents`,
	).Scan(&intents).Error; err != nil {
		t.Fatal(err)
	}
	if intents != 0 {
		t.Fatalf("signed intents = %d, want 0", intents)
	}
}
