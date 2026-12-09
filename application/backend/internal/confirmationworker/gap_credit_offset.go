package confirmationworker

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The credited gaps the transaction's posted effects repeat: the transaction the operator named, in any case and with or
// without 0x, then the same wallet and asset and the gap's whole amount. Read from the credited gaps, which are few:
// a payment to many customers costs one probe.
const repeatedGapCreditsSQL = `
	SELECT gap.id AS incident_id, gap.deposit_wallet_id, credit.id, credit.ledger_account_id,
	       credit.blockchain_id, credit.chain_asset_id, credit.direction, credit.amount
	  FROM chain_transactions AS chain_tx
	  JOIN deposit_gap_incidents AS gap
	    ON gap.blockchain_id = chain_tx.blockchain_id AND gap.status = 'credited'
	   AND lower(regexp_replace(gap.credit_tx_hash, '^0x', '', 'i')) = lower(regexp_replace(chain_tx.tx_hash, '^0x', '', 'i'))
	  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
	  JOIN ledger_postings AS credit ON credit.id = gap.posting_id
	 WHERE chain_tx.id = ?
	   AND gap.delta = (
	       SELECT sum(effect.amount)
	         FROM chain_events AS event
	         JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
	        WHERE event.chain_transaction_id = chain_tx.id AND event.status = 'canonical'
	          AND event.finality IN ('confirmed', 'finalized') AND effect.wallet_id = deposit.wallet_id
	          AND effect.chain_asset_id = gap.chain_asset_id AND effect.kind = 'balance_delta'
	          AND EXISTS (SELECT 1 FROM ledger_postings AS posted WHERE posted.chain_effect_id = effect.id))
	 ORDER BY gap.deposit_wallet_id, gap.chain_asset_id, gap.closed_at, gap.id
	   FOR UPDATE OF gap`

// C-08: an operator's gap credit and the chain effect a decoder or a history walk later posts for the same movement
// both counted. The effect stands and the credit is reversed beside it, in its transaction; a partial or unnamed
// match is the operator's (reverse-gap-credit).
func supersedeGapCredits(tx *gorm.DB, workerID string, transaction *models.ChainTransaction, now time.Time) error {
	var rows []struct {
		IncidentID      uuid.UUID `gorm:"column:incident_id"`
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		models.LedgerPosting
	}
	if err := tx.Raw(repeatedGapCreditsSQL, transaction.ID).Scan(&rows).Error; err != nil {
		return fmt.Errorf("find the gap credits the transaction repeats: %w", err)
	}
	var credits []models.LedgerPosting
	var incidents []uuid.UUID
	offset := make(map[[2]uuid.UUID]bool, len(rows))
	for _, row := range rows {
		// One movement offsets one credit, the first credited.
		if key := [2]uuid.UUID{row.DepositWalletID, row.ChainAssetID}; !offset[key] {
			offset[key] = true
			credits = append(credits, row.LedgerPosting)
			incidents = append(incidents, row.IncidentID)
		}
	}
	if len(credits) == 0 {
		return nil
	}
	metadata, err := json.Marshal(map[string]any{
		"reason": "chain_effect_repeats_gap_credit", "chain_transaction_id": transaction.ID.String(),
		"tx_hash": transaction.TxHash, "deposit_gap_incident_ids": incidents,
	})
	if err != nil {
		return err
	}
	audit := models.AuditEvent{
		ID: uuid.New(), ActorType: models.AuditActorTypeWorker, ActorID: workerID, Action: "deposit_gap.superseded",
		TargetType: "chain_transaction", TargetID: transaction.ID.String(), Metadata: datatypes.JSON(metadata),
		OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return fmt.Errorf("audit the superseded gap credits: %w", err)
	}
	if err := appendExactPostingReversals(tx, workerID, credits, audit.ID, now); err != nil {
		return fmt.Errorf("reverse the gap credits the transaction repeats: %w", err)
	}
	superseded := tx.Exec(`
		UPDATE deposit_gap_incidents AS gap SET status = 'superseded', reversal_posting_id = reversal.id
		  FROM ledger_postings AS reversal
		 WHERE reversal.reverses_posting_id = gap.posting_id AND reversal.audit_event_id = ?
		   AND gap.id = ANY (?::uuid[]) AND gap.status = 'credited'`, audit.ID, skipArray(incidents))
	if superseded.Error != nil {
		return fmt.Errorf("supersede the gap credits the transaction repeats: %w", superseded.Error)
	}
	if superseded.RowsAffected != int64(len(credits)) {
		return fmt.Errorf("superseded %d gap credits, want %d", superseded.RowsAffected, len(credits))
	}
	for _, incident := range incidents {
		if err := depositrecon.WriteCreditEvent(tx, incident, depositrecon.CreditReversedEvent,
			depositrecon.ReversedByChainEffect, &transaction.ID); err != nil {
			return err
		}
	}
	return nil
}
