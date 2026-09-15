// Package scan owns the chain-neutral canonical live-ingestion lane: the
// lease, the cursor, reorg detection and rewind, the spend fence, and the
// atomic checkpoint advance. A chain supplies a Source that reads its node and
// a Decoder that turns one observation into the canonical envelope; the
// observation type stays chain-owned. A historical indexer cannot implement
// Source: it has no continuously verified head.
package scan

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

var emptyMetadata = json.RawMessage(`{}`)

// Head is a hash-bound node position; a height without its hash cannot be
// used for reorg detection.
type Head struct {
	Position uint64
	Hash     string
}

// Heads is one node observation. Safe and Finalized are nil when the node has
// no such tag and configuration does not require one.
type Heads struct {
	Observed   Head
	Safe       *Head
	Finalized  *Head
	ObservedAt time.Time
}

// BlockHeader is the contents-free block identity used for checkpoint
// provisioning and reorg ancestry walks.
type BlockHeader struct {
	Position   uint64
	Hash       string
	ParentHash string
	BlockTime  time.Time
	// Metadata is what a chain records beside the block's identity, persisted
	// as the block row's jsonb. Solana writes its block height here: slots
	// and heights are different counters, and a transaction's blockhash
	// horizon is a height.
	Metadata map[string]any
}

// BlockEnvelope is a complete node observation for one block; the checkpoint
// advances only after every observation has committed with it.
type BlockEnvelope[O any] struct {
	Position     uint64
	Hash         string
	ParentHash   string
	BlockTime    time.Time
	Metadata     map[string]any
	Observations []O
}

// Header is the envelope's block identity without its contents.
func (e BlockEnvelope[O]) Header() BlockHeader {
	return BlockHeader{
		Position: e.Position, Hash: e.Hash,
		ParentHash: e.ParentHash, BlockTime: e.BlockTime, Metadata: e.Metadata,
	}
}

// DecodedTransaction carries transaction-level fields needed by the
// chain_transactions writer together with canonical event/effect envelopes.
type DecodedTransaction struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	SenderAddress    string
	RecipientAddress *string
	Succeeded        bool
	Fee              *ledger.ExactAmount
	RawFee           *string
	Events           []Event
}

// Event is a source- and network-independent canonical event; blockchain,
// source, finality, revision and block identity are persistence concerns.
type Event struct {
	EventKey        string
	TxID            string
	EventKind       string
	ContractAddress *string
	LogIndex        *uint64
	Effects         []Effect
}

// Effect is one stable signed ledger slot. RawAmount is the signed canonical
// atomic integer while Amount is the corresponding signed display value.
type Effect struct {
	EffectKey    string
	EffectIndex  int
	ChainAssetID uuid.UUID
	Address      string
	Amount       ledger.ExactAmount
	RawAmount    string
	Kind         models.ChainEffectKind
}

// CanonicalTransaction maps a pure decoder output into the shared write
// contract. observationPrefix identifies the node/provider record; canonical
// monetary identity remains EventKey.
func CanonicalTransaction(
	decoded DecodedTransaction,
	blockID *uuid.UUID,
	eventTime *time.Time,
	observationPrefix string,
) (canonical.Transaction, error) {
	observationPrefix = strings.TrimSpace(observationPrefix)
	if observationPrefix == "" {
		return canonical.Transaction{}, errors.New("canonical observation prefix is required")
	}
	if decoded.BlockNumber > math.MaxInt64 || decoded.TransactionIndex > math.MaxInt64 {
		return canonical.Transaction{}, errors.New("decoded position exceeds persistence range")
	}
	// The event time is copied into UTC: events are compared structurally, so
	// a batch must never carry a location-bearing node time.
	if eventTime != nil {
		utc := eventTime.UTC()
		eventTime = &utc
	}
	succeeded := decoded.Succeeded
	transaction := canonical.Transaction{
		TxHash: decoded.TxHash,
		Block: canonical.BlockReference{
			ID:       blockID,
			Position: int64(decoded.BlockNumber),
			Hash:     decoded.BlockHash,
		},
		TransactionIndex: int64(decoded.TransactionIndex),
		SenderAddress:    stringPointer(decoded.SenderAddress),
		RecipientAddress: decoded.RecipientAddress,
		Fee:              decoded.Fee,
		RawFee:           decoded.RawFee,
		Succeeded:        &succeeded,
		Metadata:         append(json.RawMessage(nil), emptyMetadata...),
		Events:           make([]canonical.Event, 0, len(decoded.Events)),
	}
	for _, decodedEvent := range decoded.Events {
		eventMetadata, err := canonicalEventMetadata(decodedEvent)
		if err != nil {
			return canonical.Transaction{}, err
		}
		event := canonical.Event{
			EventKey:       decodedEvent.EventKey,
			TxID:           decodedEvent.TxID,
			EventKind:      decodedEvent.EventKind,
			ObservationKey: observationPrefix + ":" + decodedEvent.EventKey,
			EventTime:      eventTime,
			Metadata:       eventMetadata,
			Effects:        make([]canonical.Effect, 0, len(decodedEvent.Effects)),
		}
		for _, decodedEffect := range decodedEvent.Effects {
			event.Effects = append(event.Effects, canonical.Effect{
				EffectKey:    decodedEffect.EffectKey,
				EffectIndex:  decodedEffect.EffectIndex,
				ChainAssetID: decodedEffect.ChainAssetID,
				Address:      decodedEffect.Address,
				Amount:       decodedEffect.Amount,
				RawAmount:    decodedEffect.RawAmount,
				Kind:         decodedEffect.Kind,
				Metadata:     append(json.RawMessage(nil), emptyMetadata...),
			})
		}
		transaction.Events = append(transaction.Events, event)
	}
	return transaction, nil
}

// canonicalEventMetadata carries the contract identity of a token event; a
// native transfer has neither field.
func canonicalEventMetadata(event Event) (json.RawMessage, error) {
	metadata := struct {
		ContractAddress *string `json:"contract_address,omitempty"`
		LogIndex        *uint64 `json:"log_index,omitempty"`
	}{
		ContractAddress: event.ContractAddress,
		LogIndex:        event.LogIndex,
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode canonical event metadata: %w", err)
	}
	return encoded, nil
}

// stringPointer maps a decoder's plain string onto a nullable column, treating
// "" as absent: chain_transactions.sender_address refuses an empty string but
// accepts NULL, which is how a Bitcoin transaction says it has no sender.
func stringPointer(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	copy := value
	return &copy
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
