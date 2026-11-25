package repositories_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestConfirmationWorkerRepeatedSameHashReorgMaintainsExactDepositPostingChain(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "confirmation-repeated-reorg")
	controlled := "0x" + strings.Repeat("aa", 20)
	uncontrolled := "0x" + strings.Repeat("bb", 20)
	customer := customerWallet(t, db, network.seedWallet(t, controlled, true).walletID, network.assetID, "2")
	checkpointID := seedConfirmationCheckpoint(t, network, 114, 114)

	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatal(err)
	}
	batch := network.transferBatch(t, "79", 1, uncontrolled, controlled, "2000000000000000000")
	if _, err := writer.Write(t.Context(), batch); err != nil {
		t.Fatalf("write repeated-reorg deposit: %v", err)
	}

	processor, err := confirmationworker.NewProcessor(db, "repeated-reorg-confirmation-worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), network.blockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm first deposit inclusion: %v", err)
	}
	transaction := loadRepeatedReorgTransaction(t, db, network.blockchainID, batch.Transactions[0].TxHash)
	assertRepeatedReorgTransaction(t, transaction, models.ChainTransactionStateConfirmed, 1)
	assertRepeatedReorgPostingState(t, db, network.assetID, 1, "2")
	assertTransactionWallets(t, db, transaction.ID, customer)

	firstReorgAt := time.Now().UTC().Truncate(time.Microsecond)
	reverseRepeatedReorgDeposit(t, db, processor, network, transaction.ID, firstReorgAt)
	transaction = loadRepeatedReorgTransaction(t, db, network.blockchainID, transaction.TxHash)
	assertRepeatedReorgTransaction(t, transaction, models.ChainTransactionStateReverted, 2)
	assertRepeatedReorgPostingState(t, db, network.assetID, 2, "0")
	// The read shows the chain as it is now; the reverted event keeps the list to reverse.
	assertTransactionWallets(t, db, transaction.ID)

	if err := db.Transaction(func(tx *gorm.DB) error {
		return processor.ReverseReorgTx(t.Context(), tx, transaction.ID, firstReorgAt.Add(time.Microsecond))
	}); err != nil {
		t.Fatalf("replay first deposit reorg: %v", err)
	}
	assertRepeatedReorgPostingState(t, db, network.assetID, 2, "0")

	reincludeRepeatedReorgDeposit(t, db, network, checkpointID, transaction.ID)
	if err := processor.ProcessNext(t.Context(), network.blockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm same-hash deposit re-inclusion: %v", err)
	}
	transaction = loadRepeatedReorgTransaction(t, db, network.blockchainID, transaction.TxHash)
	assertRepeatedReorgTransaction(t, transaction, models.ChainTransactionStateConfirmed, 3)
	assertRepeatedReorgPostingState(t, db, network.assetID, 3, "2")
	assertTransactionWallets(t, db, transaction.ID, customer)
	if err := processor.ProcessNext(t.Context(), network.blockchainID, confirmationTestStream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("replay same-hash deposit confirmation = %v, want ErrNoTransaction", err)
	}
	assertRepeatedReorgPostingState(t, db, network.assetID, 3, "2")

	secondReorgAt := time.Now().UTC().Truncate(time.Microsecond)
	reverseRepeatedReorgDeposit(t, db, processor, network, transaction.ID, secondReorgAt)
	transaction = loadRepeatedReorgTransaction(t, db, network.blockchainID, transaction.TxHash)
	assertRepeatedReorgTransaction(t, transaction, models.ChainTransactionStateReverted, 4)
	assertRepeatedReorgPostingState(t, db, network.assetID, 4, "0")
	if err := db.Transaction(func(tx *gorm.DB) error {
		return processor.ReverseReorgTx(t.Context(), tx, transaction.ID, secondReorgAt.Add(time.Microsecond))
	}); err != nil {
		t.Fatalf("replay second deposit reorg: %v", err)
	}
	assertRepeatedReorgPostingState(t, db, network.assetID, 4, "0")

	assertRepeatedReorgPostingAncestry(t, db, transaction.ID)
	assertRepeatedReorgAudits(t, db, transaction)
	assertRepeatedReorgOutbox(t, db, network.blockHash, transaction.ID)
	// Events orphan before each reversal here, so only a list kept from the confirmation reaches the revert.
	for _, eventType := range []string{"transaction.confirmed", "transaction.reverted"} {
		events := transactionEventWallets(t, db, transaction.ID, eventType)
		if len(events) != 2 {
			t.Fatalf("%s events = %d, want 2", eventType, len(events))
		}
		for index, wallets := range events {
			if !reflect.DeepEqual(wallets, []namedWallet{customer}) {
				t.Fatalf("%s #%d wallets = %+v, want the one customer address %+v", eventType, index+1, wallets, customer)
			}
		}
	}

	var outboundCases int64
	if err := db.Model(&models.OutboundCanonicalReorgCase{}).
		Where("chain_transaction_id = ?", transaction.ID).Count(&outboundCases).Error; err != nil {
		t.Fatal(err)
	}
	if outboundCases != 0 {
		t.Fatalf("deposit-only repeated reorg created %d outbound cases", outboundCases)
	}
}

func reverseRepeatedReorgDeposit(
	t *testing.T,
	db *gorm.DB,
	processor *confirmationworker.Processor,
	network canonicalWriterNetwork,
	transactionID uuid.UUID,
	now time.Time,
) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.ChainEvent{}).Where("chain_transaction_id = ?", transactionID).
			Updates(map[string]any{
				"status": models.ChainEventStatusOrphaned, "finality": models.ChainFinalityProvisional,
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.ChainBlock{}).Where("id = ?", network.blockID).
			Updates(map[string]any{"status": models.ChainBlockStatusOrphaned, "updated_at": now}).Error; err != nil {
			return err
		}
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state = 'confirmed'", transactionID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count": int64(0), "remaining_confirmation_count": int64(14),
				"progress_percent": int16(0), "required_position": nil, "processed_position": nil,
				"confirmed_at": nil, "reverted_at": now, "scanner_stale": true,
				"scanner_lag": nil, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("mark deposit transaction reverted: rows=%d", result.RowsAffected)
		}
		return processor.ReverseReorgTx(t.Context(), tx, transactionID, now)
	}); err != nil {
		t.Fatalf("atomically reverse repeated-reorg deposit: %v", err)
	}
}

func reincludeRepeatedReorgDeposit(
	t *testing.T,
	db *gorm.DB,
	network canonicalWriterNetwork,
	checkpointID, transactionID uuid.UUID,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.ChainBlock{}).Where("id = ?", network.blockID).
			Updates(map[string]any{
				"status": models.ChainBlockStatusCanonical, "finality": models.ChainFinalityProvisional,
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state = 'reverted'", transactionID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateDetected,
				"inclusion_block_id": network.blockID, "inclusion_position": int64(100),
				"inclusion_block_hash":       network.blockHash,
				"current_confirmation_count": int64(0), "remaining_confirmation_count": int64(14),
				"progress_percent": int16(0), "required_position": nil, "processed_position": nil,
				"confirmation_calculated_at": now, "confirmed_at": nil, "reverted_at": nil,
				"scanner_stale": true, "scanner_lag": nil, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("reinclude deposit transaction: rows=%d", result.RowsAffected)
		}
		if err := tx.Model(&models.ChainEvent{}).Where("chain_transaction_id = ?", transactionID).
			Updates(map[string]any{
				"block_id": network.blockID, "block_position": int64(100), "block_hash": network.blockHash,
				"status": models.ChainEventStatusObserved, "finality": models.ChainFinalityProvisional,
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("reinclude repeated-reorg deposit at same block: %v", err)
	}
	advanceConfirmationCheckpoint(t, db, checkpointID, 114, 114)
}

func loadRepeatedReorgTransaction(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	txHash string,
) models.ChainTransaction {
	t.Helper()
	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	return transaction
}

func assertRepeatedReorgTransaction(
	t *testing.T,
	transaction models.ChainTransaction,
	state models.ChainTransactionState,
	generation int64,
) {
	t.Helper()
	if transaction.State != state || transaction.CanonicalityGeneration != generation {
		t.Fatalf("repeated-reorg transaction = state:%s generation:%d, want %s/%d",
			transaction.State, transaction.CanonicalityGeneration, state, generation)
	}
}

func assertRepeatedReorgPostingState(
	t *testing.T,
	db *gorm.DB,
	assetID uuid.UUID,
	wantPostings int,
	wantBalance string,
) {
	t.Helper()
	var postings int64
	if err := db.Model(&models.ProjectAssetPosting{}).
		Where("chain_asset_id = ?", assetID).Count(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if postings != int64(wantPostings) {
		t.Fatalf("repeated-reorg posting count = %d, want %d", postings, wantPostings)
	}
	var balance string
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)::text
		  FROM project_asset_postings
		 WHERE chain_asset_id = ?
	`, assetID).Scan(&balance).Error; err != nil {
		t.Fatal(err)
	}
	if balance != wantBalance {
		t.Fatalf("repeated-reorg balance = %s, want %s", balance, wantBalance)
	}
}

func assertRepeatedReorgPostingAncestry(t *testing.T, db *gorm.DB, transactionID uuid.UUID) {
	t.Helper()
	var postings []models.ProjectAssetPosting
	if err := db.Raw(`
		WITH RECURSIVE posting_chain AS (
			SELECT posting.*, 0 AS depth
			  FROM project_asset_postings posting
			  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
			  JOIN chain_events event ON event.id = effect.event_id
			 WHERE event.chain_transaction_id = ?
			UNION ALL
			SELECT child.*, parent.depth + 1
			  FROM project_asset_postings child
			  JOIN posting_chain parent ON child.reverses_posting_id = parent.id
		)
		SELECT * FROM posting_chain ORDER BY depth
	`, transactionID).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 4 {
		t.Fatalf("repeated-reorg posting ancestry = %#v", postings)
	}
	for index, posting := range postings {
		wantDirection := models.ProjectAssetPostingDirectionCredit
		if index%2 == 1 {
			wantDirection = models.ProjectAssetPostingDirectionDebit
		}
		if posting.Direction != wantDirection || posting.Amount.String() != "2" ||
			(index == 0 && (posting.ChainEffectID == nil || posting.ReversesPostingID != nil)) ||
			(index > 0 && (posting.ChainEffectID != nil || posting.ReversesPostingID == nil ||
				*posting.ReversesPostingID != postings[index-1].ID)) {
			t.Fatalf("repeated-reorg posting %d = %#v", index, posting)
		}
	}
}

func assertRepeatedReorgAudits(
	t *testing.T,
	db *gorm.DB,
	transaction models.ChainTransaction,
) {
	t.Helper()
	var audits []models.AuditEvent
	if err := db.Where(
		"target_type = 'chain_transaction' AND target_id = ? AND action IN ?",
		transaction.ID.String(),
		[]string{"ledger.chain_effects.reversed", "ledger.chain_effects.reapplied"},
	).Order("occurred_at, id").Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 3 {
		t.Fatalf("repeated-reorg audits = %#v", audits)
	}
	counts := map[string]int{}
	for _, audit := range audits {
		counts[audit.Action]++
		var metadata map[string]string
		if err := json.Unmarshal(audit.Metadata, &metadata); err != nil {
			t.Fatal(err)
		}
		if metadata["chain_transaction_id"] != transaction.ID.String() ||
			metadata["tx_hash"] != transaction.TxHash || metadata["reason"] == "" ||
			len(metadata) > 4 {
			t.Fatalf("repeated-reorg audit metadata = %#v", metadata)
		}
	}
	if counts["ledger.chain_effects.reversed"] != 2 || counts["ledger.chain_effects.reapplied"] != 1 {
		t.Fatalf("repeated-reorg audit actions = %#v", counts)
	}
}

func assertRepeatedReorgOutbox(
	t *testing.T,
	db *gorm.DB,
	blockHash string,
	transactionID uuid.UUID,
) {
	t.Helper()
	type statusEvent struct {
		DeduplicationKey string          `gorm:"column:deduplication_key"`
		EventType        string          `gorm:"column:event_type"`
		Payload          json.RawMessage `gorm:"column:payload"`
	}
	var events []statusEvent
	if err := db.Table("outbox_events").
		Where("aggregate_id = ? AND event_type IN ?", transactionID.String(),
			[]string{"transaction.confirmed", "transaction.reverted"}).
		Order("occurred_at, id").Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 {
		t.Fatalf("repeated-reorg status events = %#v", events)
	}
	for index, event := range events {
		generation := index + 1
		status := "confirmed"
		coordinateKey := "inclusion_block_hash"
		if generation%2 == 0 {
			status = "reverted"
			coordinateKey = "former_inclusion_block_hash"
		}
		wantKey := fmt.Sprintf(
			"chain-transaction:%s:%s:%s:canonicality-generation:%d",
			transactionID, status, blockHash, generation,
		)
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if event.EventType != "transaction."+status || event.DeduplicationKey != wantKey ||
			payload["canonicality_generation"] != float64(generation) ||
			payload[coordinateKey] != blockHash {
			t.Fatalf("repeated-reorg status event %d = event:%#v payload:%#v", generation, event, payload)
		}
	}
}

// A customer address as transaction.* events and getTransaction name it.
type namedWallet struct {
	WalletID   string              `json:"wallet_id"`
	ExternalID string              `json:"external_id"`
	Amounts    []map[string]string `json:"amounts"`
}

// The customer address over an internal wallet row, moved by one amount of one asset.
func customerWallet(t *testing.T, db *gorm.DB, walletID, assetID uuid.UUID, amount string) namedWallet {
	t.Helper()
	var deposit struct {
		ID         uuid.UUID `gorm:"column:id"`
		ExternalID string    `gorm:"column:external_id"`
	}
	if err := db.Raw(`SELECT id, external_id FROM deposit_wallets WHERE wallet_id = ?`, walletID).
		Scan(&deposit).Error; err != nil || deposit.ID == uuid.Nil {
		t.Fatalf("load the customer address of wallet %s: %+v (err %v)", walletID, deposit, err)
	}
	return namedWallet{
		WalletID: deposit.ID.String(), ExternalID: deposit.ExternalID,
		Amounts: []map[string]string{{"asset_id": assetID.String(), "amount": amount}},
	}
}

func assertTransactionWallets(t *testing.T, db *gorm.DB, transactionID uuid.UUID, want ...namedWallet) {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	var got []namedWallet
	for _, wallet := range record.Wallets {
		named := namedWallet{WalletID: wallet.WalletID.String(), ExternalID: wallet.ExternalID}
		for _, amount := range wallet.Amounts {
			named.Amounts = append(named.Amounts, map[string]string{
				"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String(),
			})
		}
		got = append(got, named)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction wallets = %+v, want %+v", got, want)
	}
}

// Each event's wallets, oldest first; nil where an event names none.
func transactionEventWallets(t *testing.T, db *gorm.DB, transactionID uuid.UUID, eventType string) [][]namedWallet {
	t.Helper()
	var payloads []string
	if err := db.Raw(`
		SELECT COALESCE(payload->'wallets', 'null')::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = ?
		 ORDER BY occurred_at, id`, transactionID.String(), eventType).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	lists := make([][]namedWallet, len(payloads))
	for index, payload := range payloads {
		if err := json.Unmarshal([]byte(payload), &lists[index]); err != nil {
			t.Fatalf("%s wallets %q: %v", eventType, payload, err)
		}
	}
	return lists
}
