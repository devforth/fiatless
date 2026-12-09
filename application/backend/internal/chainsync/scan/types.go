// Package scan is the chain-neutral live lane; an indexer cannot be a Source (no verified head).
package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

var emptyMetadata = json.RawMessage(`{}`)

type Head struct {
	Position uint64
	Hash     string
}

// Safe and Finalized are nil when the node has no such tag and none is required.
type Heads struct {
	Observed   Head
	Safe       *Head
	Finalized  *Head
	ObservedAt time.Time
}

type BlockHeader struct {
	Position   uint64
	Hash       string
	ParentHash string
	BlockTime  time.Time
	// Persisted as jsonb. Solana stores its block height here: slots are not heights, and
	// a blockhash horizon counts heights.
	Metadata map[string]any
}

// The checkpoint advances only after every observation commits with it.
type BlockEnvelope[O any] struct {
	Position     uint64
	Hash         string
	ParentHash   string
	BlockTime    time.Time
	Metadata     map[string]any
	Observations []O
}

func (e BlockEnvelope[O]) Header() BlockHeader {
	return BlockHeader{
		Position: e.Position, Hash: e.Hash,
		ParentHash: e.ParentHash, BlockTime: e.BlockTime, Metadata: e.Metadata,
	}
}

// Replay is Source.Block for a block already in memory.
func (e BlockEnvelope[O]) Replay(visit func(O) error) (BlockHeader, error) {
	for _, observation := range e.Observations {
		if err := visit(observation); err != nil {
			return BlockHeader{}, err
		}
	}
	return e.Header(), nil
}

// A source whose client hands over whole blocks: go-ethereum's typed calls, Tron's protobuf messages.
type EnvelopeSource[O any] interface {
	Heads(context.Context) (Heads, error)
	Header(context.Context, uint64) (BlockHeader, error)
	Block(context.Context, uint64) (BlockEnvelope[O], error)
}

// Envelopes serves an EnvelopeSource as a Source.
func Envelopes[O any](source EnvelopeSource[O]) Source[O] {
	return envelopes[O]{source}
}

type envelopes[O any] struct{ EnvelopeSource[O] }

func (e envelopes[O]) Block(ctx context.Context, position uint64, visit func(O) error) (BlockHeader, error) {
	envelope, err := e.EnvelopeSource.Block(ctx, position)
	if err != nil {
		return BlockHeader{}, err
	}
	return envelope.Replay(visit)
}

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
	// The transaction's own JSON object, such as the destination tag an XRPL payment named; nil stores {}.
	Metadata json.RawMessage
}

type Event struct {
	EventKey        string
	TxID            string
	EventKind       string
	ContractAddress *string
	LogIndex        *uint64
	Effects         []Effect
}

type Effect struct {
	EffectKey    string
	EffectIndex  int
	ChainAssetID uuid.UUID
	Address      string
	Amount       ledger.ExactAmount
	RawAmount    string
	Kind         models.ChainEffectKind
}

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
	// UTC: events are compared structurally, so a location-bearing time would differ.
	if eventTime != nil {
		utc := eventTime.UTC()
		eventTime = &utc
	}
	succeeded := decoded.Succeeded
	metadata := emptyMetadata
	if len(decoded.Metadata) > 0 {
		metadata = decoded.Metadata
	}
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
		Metadata:         append(json.RawMessage(nil), metadata...),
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

// "" becomes NULL: sender_address refuses an empty string (a Bitcoin transaction has no sender).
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
