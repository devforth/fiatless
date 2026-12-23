package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// count sent payouts like template, each with a signed intent and a confirmed nonce allocation. Written with the
// guards off.
func settledCopiesOf(t *testing.T, fixture preparationFixture, template uuid.UUID, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT md5('settled-w' || i)::uuid, blockchain_id, chain_asset_id, amount, 'address', destination_address,
			         'normal', 'broadcast', NULL, '0x' || md5('settled-t' || i) || md5('settled-u' || i), now(), 1,
			         'evm-settled', now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) AS i WHERE id = ?`, count, template)
	})
	testutil.WithTriggersDisabled(t, fixture.db, "evm_nonce_allocations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_nonce_allocations (
				id, nonce_state_id, blockchain_id, address, withdrawal_id, generation, nonce, allocation_fencing_token,
				withdrawal_fencing_token, allocated_by, status, signed_at, broadcast_at)
			SELECT md5('settled-a' || i)::uuid, state.id, state.blockchain_id, state.address, md5('settled-w' || i)::uuid,
			       1, i, i, 1, 'evm-settled', 'confirmed', now(), now()
			  FROM evm_account_nonce_states AS state, generate_series(1, ?) AS i
			 WHERE state.blockchain_id = ? AND state.address = ?`, count, fixture.blockchainID, fixture.signerAddress)
	})
	testutil.WithTriggersDisabled(t, fixture.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, evm_nonce_allocation_id, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				signer_key_reference, signed_by, signed_at)
			SELECT md5('settled-i' || i)::uuid, md5('settled-w' || i)::uuid, ?, ?, 1, 1, 'evm', '{}',
			       md5('settled-a' || i)::uuid, '0x' || md5('settled-t' || i) || md5('settled-u' || i), '\x01',
			       decode(md5('settled-t' || i) || md5('settled-u' || i), 'hex'), 'key', 'evm-settled', now()
			  FROM generate_series(1, ?) AS i`, fixture.blockchainID, fixture.nativeAssetID, count)
	})
}

// The claim probes each candidate's intents, allocations and quarantine case by key: on a live install's statistics,
// behind more queued payouts than settled sends and cases, it read each table whole for each candidate.
func TestTheEVMClaimProbesEachCandidatesSendsByKeyOnLiveStatistics(t *testing.T) {
	t.Parallel()
	const settled, small, large = 1000, 20, 2000
	fixture := seedPreparationFixture(t)
	template := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1000000")
	seedNonceCursor(t, fixture, 0)
	settledCopiesOf(t, fixture, template, settled)
	// As many payouts set aside for an operator, due like the rest.
	copiesOf(t, fixture.db, template, settled, "")
	testutil.MustExec(t, fixture.db, `
		INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id, failure_code, consecutive_failures,
		       first_failed_at, quarantined_at)
		SELECT 'payout', id, blockchain_id, 'evm-set-aside', 3, now(), now() FROM withdrawals
		 WHERE status = 'queued' AND id <> ?`, template)
	copiesOf(t, fixture.db, template, small-1, "")
	networks := []uuid.UUID{fixture.blockchainID}
	funded := treasuryReading{fixture.nativeAssetID: treasuryBalance{
		blockchainID: fixture.blockchainID, atomic: new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil),
		maximumFee: big.NewInt(feeCeilingWei),
	}}
	sends := []string{"signed_transaction_intents", "evm_nonce_allocations", "lane_item_quarantine"}
	reads := func(queued int) int64 {
		testutil.LiveStatistics(t, fixture.db)
		var read int64
		// Rolled back, so each queue is claimed from scratch.
		_ = fixture.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := testutil.RowsRead(t, tx, sends...)
			if execution, err := store.claimFundable(context.Background(), "plan-probe", time.Minute, networks,
				funded); err != nil || execution == nil {
				t.Fatalf("the claim behind %d payouts the treasury funds = %v, want one", queued, err)
			}
			read = testutil.RowsRead(t, tx, sends...) - before
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d payouts over %d settled sends and cases read %d of their rows", queued, settled, read)
		return read
	}
	behindSmall := reads(small)
	copiesOf(t, fixture.db, template, large-small, "")
	// Half a table for each more payout: the set-aside payouts' own rows are read again as the plan joins them.
	if grown := reads(large) - behindSmall; grown >= (large-small)*settled/2 {
		t.Fatalf("%d more payouts read %d more intents, allocations and cases: the claim reads a table whole for each "+
			"candidate", large-small, grown)
	}
}

// The claim reads the addresses that are sending now once, not once per payout it passes over: with no statistics it
// read the whole queue again for each payout the treasury cannot fund.
func TestTheEVMClaimReadsTheHeldLanesOnceWithNoStatistics(t *testing.T) {
	t.Parallel()
	const small, large = 20, 2000
	fixture := seedPreparationFixture(t)
	template := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1000")
	unfunded := treasuryReading{fixture.nativeAssetID: treasuryBalance{
		blockchainID: fixture.blockchainID, atomic: big.NewInt(oneEther / 2), maximumFee: big.NewInt(feeCeilingWei),
	}}
	copiesOf(t, fixture.db, template, 200, "0.000001")
	copiesOf(t, fixture.db, template, small-1, "")
	reads := func(queued int) int64 {
		testutil.MustExec(t, fixture.db, clearStatistics)
		var read int64
		_ = fixture.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := testutil.RowsRead(t, tx, "withdrawals")
			if _, err := store.claimFundable(context.Background(), "plan-probe", time.Minute,
				[]uuid.UUID{fixture.blockchainID}, unfunded); !errors.Is(err, ErrNoWithdrawal) {
				t.Fatalf("the claim behind %d payouts the treasury cannot fund = %v, want none", queued, err)
			}
			read = testutil.RowsRead(t, tx, "withdrawals") - before
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d payouts read %d rows of withdrawals", queued, read)
		return read
	}
	behindSmall := reads(small)
	copiesOf(t, fixture.db, template, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*large/2 {
		t.Fatalf("%d more payouts read %d more rows: the claim reads the queue again for each payout", large-small, grown)
	}
}
