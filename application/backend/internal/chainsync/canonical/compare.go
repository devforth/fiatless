package canonical

import (
	"bytes"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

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

func canonicalJSONEqual(left, right []byte) bool {
	leftCanonical, leftErr := canonicalObject(left)
	rightCanonical, rightErr := canonicalObject(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftCanonical, rightCanonical)
}

// A compared field, as stored and as it came in.
type difference struct{ field, stored, incoming string }

func firstDifference(fields []difference) difference {
	for _, field := range fields {
		if field.stored != field.incoming {
			return field
		}
	}
	return difference{field: "content"}
}

// Names what transactionEnvelopeMatches refused: an outcome or fee one side does not know differs from nothing.
func transactionDifference(stored *models.ChainTransaction, incoming *Transaction) difference {
	fields := []difference{
		{"transaction sender_address", orNone(stored.SenderAddress), orNone(incoming.SenderAddress)},
		{"transaction recipient_address", orNone(stored.RecipientAddress), orNone(incoming.RecipientAddress)},
	}
	if stored.Succeeded != nil && incoming.Succeeded != nil {
		fields = append(fields, difference{"transaction succeeded", orNone(stored.Succeeded), orNone(incoming.Succeeded)})
	}
	if stored.Fee != nil && incoming.Fee != nil {
		fields = append(fields, difference{"transaction fee", orNone(stored.Fee), orNone(incoming.Fee)},
			difference{"transaction raw_fee", orNone(stored.RawFee), orNone(incoming.RawFee)})
	}
	return firstDifference(fields)
}

// Names what eventHeaderMatches or effectsMatch refused.
func eventDifference(
	stored *models.ChainEvent, effects []models.ChainEffect, storedTransaction *models.ChainTransaction, incoming *Event,
) difference {
	fields := []difference{
		{"chain_transaction_id", orNone(stored.ChainTransactionID), storedTransaction.ID.String()},
		{"tx_id", stored.TxID, incoming.TxID},
		{"event_kind", stored.EventKind, incoming.EventKind},
		{"metadata", canonicalText(stored.Metadata), canonicalText(incoming.Metadata)},
	}
	for index := range min(len(effects), len(incoming.Effects)) {
		was, now := effects[index], incoming.Effects[index]
		at := "effect " + was.EffectKey + " "
		fields = append(fields,
			difference{at + "effect_key", was.EffectKey, now.EffectKey},
			difference{at + "effect_index", fmt.Sprint(was.EffectIndex), fmt.Sprint(now.EffectIndex)},
			difference{at + "chain_asset_id", was.ChainAssetID.String(), now.ChainAssetID.String()},
			difference{at + "address", was.Address, now.Address},
			difference{at + "amount", was.Amount.String(), now.Amount.String()},
			difference{at + "raw_amount", was.RawAmount, now.RawAmount},
			difference{at + "kind", string(was.Kind), string(now.Kind)},
			difference{at + "metadata", canonicalText(was.Metadata), canonicalText(now.Metadata)})
	}
	return firstDifference(append(fields,
		difference{"effect count", fmt.Sprint(len(effects)), fmt.Sprint(len(incoming.Effects))}))
}

func orNone[T any](value *T) string {
	if value == nil {
		return "none"
	}
	return fmt.Sprint(*value)
}

func canonicalText(raw []byte) string {
	text, err := canonicalObject(raw)
	if err != nil {
		return string(raw)
	}
	return string(text)
}
