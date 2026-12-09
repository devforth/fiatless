package canonical

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const canonicalContentVersion = "fiatless.chain-event.v1"

type eventDigestPayload struct {
	Version      string          `json:"version"`
	BlockchainID string          `json:"blockchain_id"`
	Transaction  transactionPart `json:"transaction"`
	Event        eventPart       `json:"event"`
}

type transactionPart struct {
	TxHash           string  `json:"tx_hash"`
	SenderAddress    *string `json:"sender_address"`
	RecipientAddress *string `json:"recipient_address"`
	Fee              *string `json:"fee"`
	RawFee           *string `json:"raw_fee"`
	Succeeded        *bool   `json:"succeeded"`
}

type eventPart struct {
	EventKey  string          `json:"event_key"`
	TxID      string          `json:"tx_id"`
	EventKind string          `json:"event_kind"`
	Metadata  json.RawMessage `json:"metadata"`
	Effects   []effectPart    `json:"effects"`
}

type effectPart struct {
	EffectKey    string          `json:"effect_key"`
	EffectIndex  int             `json:"effect_index"`
	ChainAssetID string          `json:"chain_asset_id"`
	Address      string          `json:"address"`
	Amount       string          `json:"amount"`
	RawAmount    string          `json:"raw_amount"`
	Kind         string          `json:"kind"`
	Metadata     json.RawMessage `json:"metadata"`
}

func eventContentHash(batch preparedBatch, transaction *Transaction, event *Event) ([sha256.Size]byte, error) {
	fee := exactAmountString(transaction.Fee)
	payload := eventDigestPayload{
		Version: canonicalContentVersion, BlockchainID: batch.BlockchainID.String(),
		Transaction: transactionPart{
			TxHash:        transaction.TxHash,
			SenderAddress: transaction.SenderAddress, RecipientAddress: transaction.RecipientAddress,
			Fee: fee, RawFee: transaction.RawFee, Succeeded: transaction.Succeeded,
		},
		Event: eventDigestPart(event),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("marshal canonical event %q: %w", event.EventKey, err)
	}
	return sha256.Sum256(encoded), nil
}

func eventDigestPart(event *Event) eventPart {
	effects := make([]effectPart, len(event.Effects))
	for index, effect := range event.Effects {
		effects[index] = effectPart{
			EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
			ChainAssetID: effect.ChainAssetID.String(), Address: effect.Address,
			Amount: effect.Amount.String(), RawAmount: effect.RawAmount,
			Kind: string(effect.Kind), Metadata: effect.Metadata,
		}
	}
	sort.Slice(effects, func(left, right int) bool {
		if effects[left].EffectIndex != effects[right].EffectIndex {
			return effects[left].EffectIndex < effects[right].EffectIndex
		}
		return effects[left].EffectKey < effects[right].EffectKey
	})
	return eventPart{
		EventKey: event.EventKey, TxID: event.TxID, EventKind: event.EventKind,
		Metadata: event.Metadata, Effects: effects,
	}
}

func exactAmountString(amount *ledger.ExactAmount) *string {
	if amount == nil {
		return nil
	}
	value := amount.String()
	return &value
}

type transactionEnvelopeDigest struct {
	Version          string  `json:"version"`
	BlockchainID     string  `json:"blockchain_id"`
	TxHash           string  `json:"tx_hash"`
	Succeeded        *bool   `json:"succeeded"`
	SenderAddress    *string `json:"sender_address"`
	RecipientAddress *string `json:"recipient_address"`
	Fee              *string `json:"fee"`
	RawFee           *string `json:"raw_fee"`
}

func transactionEnvelopeHash(transaction *models.ChainTransaction) [sha256.Size]byte {
	payload := transactionEnvelopeDigest{
		Version:      canonicalContentVersion + ".transaction",
		BlockchainID: transaction.BlockchainID.String(), TxHash: transaction.TxHash,
		Succeeded:     transaction.Succeeded,
		SenderAddress: transaction.SenderAddress, RecipientAddress: transaction.RecipientAddress,
		Fee: exactAmountString(transaction.Fee), RawFee: transaction.RawFee,
	}
	encoded, _ := json.Marshal(payload)
	return sha256.Sum256(encoded)
}

func incomingTransactionEnvelopeHash(blockchainID uuid.UUID, transaction *Transaction) [sha256.Size]byte {
	payload := transactionEnvelopeDigest{
		Version:      canonicalContentVersion + ".transaction",
		BlockchainID: blockchainID.String(), TxHash: transaction.TxHash,
		Succeeded:     transaction.Succeeded,
		SenderAddress: transaction.SenderAddress, RecipientAddress: transaction.RecipientAddress,
		Fee: exactAmountString(transaction.Fee), RawFee: transaction.RawFee,
	}
	encoded, _ := json.Marshal(payload)
	return sha256.Sum256(encoded)
}

type observationDigestRow struct {
	Source      models.ChainEventSource
	ContentHash []byte
}

func loadAndCompareEvent(
	tx *gorm.DB,
	storedEvent *models.ChainEvent,
	storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incomingEvent *Event,
	incomingHash [sha256.Size]byte,
) ([sha256.Size]byte, models.ChainEventSource, bool, error) {
	storedEffects, matches, err := compareStoredEvent(
		tx, storedEvent, storedTransaction, incomingEvent,
	)
	if err != nil {
		return [sha256.Size]byte{}, "", false, err
	}
	if !matches {
		incumbentHash, hashErr := storedEventContentHash(storedEvent, storedTransaction, incomingTransaction, storedEffects)
		return incumbentHash, storedEvent.Source, false, hashErr
	}

	// Only observations of the same block must agree: another inclusion charged its own fee and outcome.
	var observations []observationDigestRow
	if err := tx.Table("chain_event_observations").
		Select("source, content_hash").
		Where("chain_event_id = ? AND blockchain_id = ? AND block_hash = ?",
			storedEvent.ID, storedEvent.BlockchainID, incomingTransaction.Block.Hash).
		Order("first_observed_at, id").Scan(&observations).Error; err != nil {
		return [sha256.Size]byte{}, "", false, fmt.Errorf("load observations for event %q: %w", storedEvent.EventKey, err)
	}
	if len(observations) == 0 {
		return incomingHash, storedEvent.Source, true, nil
	}
	compatibleHashes, err := compatibleEventContentHashes(
		storedEvent.BlockchainID, storedTransaction, incomingTransaction, incomingEvent,
	)
	if err != nil {
		return [sha256.Size]byte{}, "", false, err
	}
	for _, observation := range observations {
		if len(observation.ContentHash) != sha256.Size {
			return [sha256.Size]byte{}, "", false, fmt.Errorf("event %q has malformed persisted content digest", storedEvent.EventKey)
		}
		var incumbent [sha256.Size]byte
		copy(incumbent[:], observation.ContentHash)
		if _, compatible := compatibleHashes[incumbent]; !compatible {
			return incumbent, observation.Source, false, nil
		}
	}
	return incomingHash, observations[0].Source, true, nil
}

func compatibleEventContentHashes(
	blockchainID uuid.UUID,
	storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incomingEvent *Event,
) (map[[sha256.Size]byte]struct{}, error) {
	// A nil outcome is absent evidence, not a contradiction: digests with and without it converge.
	outcomes := []*bool{nil, incomingTransaction.Succeeded, storedTransaction.Succeeded}
	// Same for the fee: a digest taken before the fee was known converges with one that knows it.
	type feeEvidence struct {
		fee    *ledger.ExactAmount
		rawFee *string
	}
	fees := []feeEvidence{
		{nil, nil},
		{incomingTransaction.Fee, incomingTransaction.RawFee},
		{storedTransaction.Fee, storedTransaction.RawFee},
	}
	hashes := make(map[[sha256.Size]byte]struct{}, len(outcomes)*len(fees))
	for _, outcome := range outcomes {
		for _, fee := range fees {
			transaction := *incomingTransaction
			transaction.Succeeded = outcome
			transaction.Fee, transaction.RawFee = fee.fee, fee.rawFee
			hash, err := eventContentHash(preparedBatch{Batch: Batch{BlockchainID: blockchainID}}, &transaction, incomingEvent)
			if err != nil {
				return nil, err
			}
			hashes[hash] = struct{}{}
		}
	}
	return hashes, nil
}

func compareStoredEvent(
	tx *gorm.DB,
	storedEvent *models.ChainEvent,
	storedTransaction *models.ChainTransaction,
	incomingEvent *Event,
) ([]models.ChainEffect, bool, error) {
	if !eventHeaderMatches(storedEvent, storedTransaction, incomingEvent) {
		return nil, false, nil
	}

	var effects []models.ChainEffect
	if err := tx.Where("event_id = ? AND blockchain_id = ?", storedEvent.ID, storedEvent.BlockchainID).
		Order("effect_index, effect_key").Find(&effects).Error; err != nil {
		return nil, false, fmt.Errorf("load effects for event %q: %w", storedEvent.EventKey, err)
	}
	return effects, effectsMatch(effects, incomingEvent), nil
}

func eventHeaderMatches(storedEvent *models.ChainEvent, storedTransaction *models.ChainTransaction, incomingEvent *Event) bool {
	return storedEvent.ChainTransactionID != nil && *storedEvent.ChainTransactionID == storedTransaction.ID &&
		storedEvent.EventKey == incomingEvent.EventKey && storedEvent.TxID == incomingEvent.TxID &&
		storedEvent.EventKind == incomingEvent.EventKind &&
		canonicalJSONEqual(storedEvent.Metadata, incomingEvent.Metadata)
}

// The stored effects, in (effect_index, effect_key) order, equal the incoming ones.
func effectsMatch(effects []models.ChainEffect, incomingEvent *Event) bool {
	if len(effects) != len(incomingEvent.Effects) {
		return false
	}
	for index, incoming := range incomingEvent.Effects {
		stored := effects[index]
		if stored.EffectKey != incoming.EffectKey || stored.EffectIndex != incoming.EffectIndex ||
			stored.ChainAssetID != incoming.ChainAssetID || stored.Address != incoming.Address ||
			stored.Amount.Cmp(incoming.Amount) != 0 || stored.RawAmount != incoming.RawAmount ||
			stored.Kind != incoming.Kind || !canonicalJSONEqual(stored.Metadata, incoming.Metadata) {
			return false
		}
	}
	return true
}

func storedEventContentHash(
	storedEvent *models.ChainEvent,
	storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	storedEffects []models.ChainEffect,
) ([sha256.Size]byte, error) {
	event := Event{
		EventKey: storedEvent.EventKey, TxID: storedEvent.TxID, EventKind: storedEvent.EventKind,
		EventTime: storedEvent.EventTime, Metadata: append(json.RawMessage(nil), storedEvent.Metadata...),
		Effects: make([]Effect, len(storedEffects)),
	}
	for index, effect := range storedEffects {
		event.Effects[index] = Effect{
			EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
			ChainAssetID: effect.ChainAssetID, Address: effect.Address,
			Amount: effect.Amount, RawAmount: effect.RawAmount, Kind: effect.Kind,
			Metadata: append(json.RawMessage(nil), effect.Metadata...),
		}
	}
	transaction := *incomingTransaction
	transaction.TxHash = storedTransaction.TxHash
	transaction.SenderAddress = storedTransaction.SenderAddress
	transaction.RecipientAddress = storedTransaction.RecipientAddress
	transaction.Fee = storedTransaction.Fee
	transaction.RawFee = storedTransaction.RawFee
	transaction.Succeeded = storedTransaction.Succeeded
	batch := preparedBatch{Batch: Batch{
		BlockchainID: storedEvent.BlockchainID, AllowlistRevision: storedEvent.AllowlistRevision,
	}}
	return eventContentHash(batch, &transaction, &event)
}

func canonicalJSONEqual(left, right []byte) bool {
	leftCanonical, leftErr := canonicalObject(left)
	rightCanonical, rightErr := canonicalObject(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftCanonical, rightCanonical)
}
