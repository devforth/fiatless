package confirmationworker

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestAProvisionalEventAddedToAConfirmedTransactionIsConfirmedAndPosted.
//
// A token admitted after a wallet's transactions were already confirmed is
// backfilled by the history lane, which attaches NEW events to those
// transactions as observed/provisional and relies on this worker to promote
// them. Nothing did: cursor claims serve only detected and confirming
// transactions, and the late-link claim reads only canonical events. On Nile
// (2026-09-14) the first TRC-20 wallet's 42 inbound DFCN events sat
// provisional forever on confirmed transactions: the balance view read the
// wallet at -29,917 DFCN against a chain balance of zero, and nothing was
// sweepable. A confirmed transaction that owns a provisional event at its own
// inclusion block is re-claimed, the event promoted, and its effect posted,
// exactly once.
func TestAProvisionalEventAddedToAConfirmedTransactionIsConfirmedAndPosted(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-event-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToProject(t, fixture)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("materialize the canonical effect: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("postings after the canonical effect = %d, want 1", count)
	}

	// The token history lane arrives later and attaches its event, provisional.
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
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'node',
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
	// A provisional event in ANOTHER block than the transaction's inclusion is
	// a stale observation, not evidence, and must stay untouched.
	stray := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'node',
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

// TestAProvisionalEventOnAMainWalletTransactionIsPromoted: the treasury is a
// main wallet, not a deposit wallet, and its effects carry no wallet row --
// only the address. A late-event claim that finds the owner through
// deposit_wallets never sees them, so a token walked onto the treasury after
// its transactions confirmed stayed provisional forever: on Nile (2026-09-15)
// 165 DFCN events worth ten billion tokens sat observed on confirmed
// transactions while the treasury's ledger read 26,412.5. Every stored
// transaction is a tracked-address transaction, so a confirmed transaction
// with a provisional event at its own inclusion block is promoted whoever
// the effect belongs to; what gets POSTED is still decided by ownership.
func TestAProvisionalEventOnAMainWalletTransactionIsPromoted(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(fixture.db, "late-event-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToProject(t, fixture)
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
	const treasury = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o"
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
	// Promotion is not attribution: an effect nobody owns posts nothing.
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("postings after the treasury's late event = %d, want the deposit wallet's 1 only", count)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("re-claim after promotion = %v, want ErrNoTransaction", err)
	}
}
