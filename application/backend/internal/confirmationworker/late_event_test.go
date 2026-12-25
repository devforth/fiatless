package confirmationworker

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAProvisionalEventAddedToAConfirmedTransactionIsConfirmedAndPosted(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-event-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToLedger(t, fixture)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("materialize the canonical effect: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("postings after the canonical effect = %d, want 1", count)
	}

	var walletID uuid.UUID
	if err := fixture.db.Raw(`SELECT wallet_id FROM deposit_wallets WHERE address = ?`,
		fixture.depositAddress).Row().Scan(&walletID); err != nil {
		t.Fatal(err)
	}
	var tx struct {
		BlockID   uuid.UUID `gorm:"column:inclusion_block_id"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
		TxHash    string    `gorm:"column:tx_hash"`
	}
	if err := fixture.db.Raw(`SELECT inclusion_block_id, inclusion_block_hash, tx_hash FROM chain_transactions WHERE id = ?`,
		fixture.transactionID).Scan(&tx).Error; err != nil {
		t.Fatal(err)
	}
	lateEvent, lateEffect := uuid.New(), uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'indexer',
			'observed', 'provisional', 1, now(), now(), now())`,
		lateEvent, fixture.blockchainID, tx.BlockID, tx.BlockHash, fixture.transactionID,
		"tron:"+tx.TxHash+":trc20:1", tx.TxHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, 7::numeric, '7000000', 'balance_delta')`,
		lateEffect, fixture.blockchainID, lateEvent, "to:"+fixture.depositAddress,
		fixture.assetID, walletID, fixture.depositAddress)

	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("a confirmed transaction with a late provisional event was not re-claimed: %v", err)
	}
	var state struct {
		Status   string `gorm:"column:status"`
		Finality string `gorm:"column:finality"`
	}
	if err := fixture.db.Raw(`SELECT status, finality FROM chain_events WHERE id = ?`, lateEvent).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != "canonical" || state.Finality != "confirmed" {
		t.Fatalf("late event = %s/%s, want canonical/confirmed", state.Status, state.Finality)
	}
	if count := chainEffectPostings(t, fixture); count != 2 {
		t.Fatalf("postings after the late event = %d, want 2", count)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("re-claim after promotion = %v, want ErrNoTransaction", err)
	}
	// A provisional event in another block is a stale observation and must stay untouched.
	stray := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'indexer',
			'observed', 'provisional', 1, now(), now(), now())`,
		stray, fixture.blockchainID, tx.BlockID, "0x"+strings.Repeat("9c", 32), fixture.transactionID,
		"tron:"+tx.TxHash+":trc20:2", tx.TxHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, 1::numeric, '1000000', 'balance_delta')`,
		uuid.New(), fixture.blockchainID, stray, "to:"+fixture.depositAddress+":stray",
		fixture.assetID, walletID, fixture.depositAddress)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("a provisional event outside the inclusion block was claimed: %v", err)
	}
}

// The treasury's late event posts only once its walk is complete: before that, its branch is closed.
func TestAProvisionalEventOnAMainWalletTransactionIsPromoted(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-event-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToLedger(t, fixture)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("materialize the canonical effect: %v", err)
	}
	var tx struct {
		BlockID   uuid.UUID `gorm:"column:inclusion_block_id"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
		TxHash    string    `gorm:"column:tx_hash"`
	}
	if err := fixture.db.Raw(`SELECT inclusion_block_id, inclusion_block_hash, tx_hash FROM chain_transactions WHERE id = ?`,
		fixture.transactionID).Scan(&tx).Error; err != nil {
		t.Fatal(err)
	}
	treasury := fixture.treasuryAddress
	lateEvent := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'indexer',
			'observed', 'provisional', 1, now(), now(), now())`,
		lateEvent, fixture.blockchainID, tx.BlockID, tx.BlockHash, fixture.transactionID,
		"tron:"+tx.TxHash+":trc20:treasury", tx.TxHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, NULL, ?, 10000000000::numeric, '10000000000000000', 'balance_delta')`,
		uuid.New(), fixture.blockchainID, lateEvent, "to:"+treasury, fixture.assetID, treasury)

	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("a confirmed transaction with a late provisional event on the treasury was not re-claimed: %v", err)
	}
	var state struct {
		Status   string `gorm:"column:status"`
		Finality string `gorm:"column:finality"`
	}
	if err := fixture.db.Raw(`SELECT status, finality FROM chain_events WHERE id = ?`, lateEvent).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != "canonical" || state.Finality != "confirmed" {
		t.Fatalf("treasury's late event = %s/%s, want canonical/confirmed", state.Status, state.Finality)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("postings with the treasury's history pending = %d, want the deposit wallet's 1 only", count)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("re-claim after promotion = %v, want ErrNoTransaction", err)
	}

	completeTreasuryWalk(t, fixture.db, fixture.metaID, fixture.treasuryWalletID, fixture.blockchainID, 1, 1,
		fixture.assetID)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("the pass that opens the treasury's gate: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 2 {
		t.Fatalf("postings after the treasury's walk completed = %d, want its late credit too", count)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("a pass after the catch-up = %v, want ErrNoTransaction", err)
	}
}
