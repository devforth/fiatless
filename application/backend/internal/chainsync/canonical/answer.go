package canonical

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// KeepAnswer is the metadata of a block a reorg takes off the chain, set while its events are still live: what the
// block said of each transaction, by hash.
const KeepAnswer = `metadata || jsonb_build_object('answer', COALESCE((
	SELECT jsonb_object_agg(said.tx_hash, said.answer) FROM (
	       SELECT included.tx_hash, jsonb_build_object('succeeded', included.succeeded, 'fee', included.fee,
	                  'raw_fee', included.raw_fee, 'events', jsonb_object_agg(event.id, event.status = 'canonical')) AS answer
	         FROM chain_events AS event
	        CROSS JOIN LATERAL (
	              SELECT tx_hash, succeeded, fee::text AS fee, raw_fee FROM chain_transactions
	               WHERE id = event.chain_transaction_id OFFSET 0) AS included
	        WHERE event.blockchain_id = chain_blocks.blockchain_id AND event.block_position = chain_blocks.position
	          AND event.block_hash = chain_blocks.block_hash AND event.status <> 'orphaned'
	        GROUP BY included.tx_hash, included.succeeded, included.fee, included.raw_fee) AS said), '{}'))`

type answer struct {
	Succeeded *bool               `json:"succeeded"`
	Fee       *ledger.ExactAmount `json:"fee"`
	RawFee    *string             `json:"raw_fee"`
	// The stored events, whose content never changes; true where the node named it, not a history walk alone.
	Events map[uuid.UUID]bool `json:"events"`
}

// RequireSameAnswer refuses a written batch of a block that a reorg took and the node serves again, when it differs
// from the answer kept for that block, whichever blocks held its transactions since. decoded is the whole block: a
// transaction left out of the batch because it touches no tracked address is not missing.
func RequireSameAnswer(tx *gorm.DB, batch Batch, block models.ChainBlock, decoded []Transaction) error {
	var kept struct {
		Answer map[string]answer `json:"answer"`
	}
	if err := json.Unmarshal(block.Metadata, &kept); err != nil {
		return fmt.Errorf("read the answer kept for block %d: %w", block.Position, err)
	}
	if len(kept.Answer) == 0 {
		return nil
	}
	written, inBlock := make(map[string]*Transaction, len(batch.Transactions)), make(map[string]bool, len(decoded))
	for index := range decoded {
		inBlock[decoded[index].TxHash] = true
	}
	for index := range batch.Transactions {
		written[batch.Transactions[index].TxHash] = &batch.Transactions[index]
	}
	for _, hash := range slices.Sorted(maps.Keys(kept.Answer)) {
		was, now := kept.Answer[hash], written[hash]
		if now == nil {
			if inBlock[hash] {
				continue
			}
			now = &Transaction{TxHash: hash, Block: BlockReference{ID: &block.ID, Position: block.Position, Hash: *block.BlockHash}}
		} else {
			stored := models.ChainTransaction{SenderAddress: now.SenderAddress, RecipientAddress: now.RecipientAddress,
				Succeeded: was.Succeeded, Fee: was.Fee, RawFee: was.RawFee}
			if !transactionEnvelopeMatches(&stored, now) {
				return newContentConflict(preparedBatch{Batch: batch}, now, now.Events[0].EventKey, transactionDifference(&stored, now))
			}
		}
		if err := requireSameEvents(tx, batch, was, now); err != nil {
			return err
		}
	}
	return nil
}

func requireSameEvents(tx *gorm.DB, batch Batch, was answer, now *Transaction) error {
	incoming := make(map[string]*Event, len(now.Events))
	for index := range now.Events {
		incoming[now.Events[index].EventKey] = &now.Events[index]
	}
	for chunk := range slices.Chunk(slices.Collect(maps.Keys(was.Events)), insertChunk) {
		var events []models.ChainEvent
		if err := tx.Where("id IN ?", chunk).Order("event_key").Find(&events).Error; err != nil {
			return fmt.Errorf("load the events a returned block held: %w", err)
		}
		var rows []models.ChainEffect
		if err := tx.Where("event_id IN ?", chunk).Order("event_id, effect_index, effect_key").Find(&rows).Error; err != nil {
			return fmt.Errorf("load the effects a returned block held: %w", err)
		}
		effects := make(map[uuid.UUID][]models.ChainEffect, len(events))
		for _, row := range rows {
			effects[row.EventID] = append(effects[row.EventID], row)
		}
		for _, stored := range events {
			// Retired since, it keeps its content under a longer key.
			stored.EventKey, _, _ = strings.Cut(stored.EventKey, supersededKey)
			event := incoming[stored.EventKey]
			if event == nil {
				// Another revision may no longer decode it.
				if was.Events[stored.ID] && stored.AllowlistRevision == batch.AllowlistRevision {
					return newContentConflict(preparedBatch{Batch: batch}, now, stored.EventKey, difference{"event", stored.EventKind, "none"})
				}
				continue
			}
			transaction := models.ChainTransaction{ID: *stored.ChainTransactionID}
			if !eventHeaderMatches(&stored, &transaction, event) || !effectsMatch(effects[stored.ID], event) {
				return newContentConflict(preparedBatch{Batch: batch}, now, stored.EventKey,
					eventDifference(&stored, effects[stored.ID], &transaction, event))
			}
		}
	}
	return nil
}
