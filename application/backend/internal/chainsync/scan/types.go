// Package scan owns the chain-neutral canonical live-ingestion lane: the
// lease, the cursor, reorg detection and rewind, the spend fence, and the
// atomic checkpoint advance.
//
// None of that is EVM-specific. A chain supplies exactly two things — a Source
// that reads its node and a Decoder that turns one node observation into the
// canonical envelope below — and gets the whole durable ingestion contract.
// The observation type stays chain-owned, which is why Source, Decoder and
// Scanner are parameterised over it: an EVM receipt log and a Bitcoin output
// have nothing in common, and pretending otherwise would push chain detail into
// the shared machinery.
//
// Historical indexers deliberately cannot implement Source: they do not expose
// a continuously verified head and complete block contents.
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

// Head is a hash-bound node position. Persist both fields together; a height
// without its hash cannot be used for reorg detection.
type Head struct {
	Position uint64
	Hash     string
}

// Heads is one node observation. Safe and Finalized remain nil when the node
// does not implement the corresponding standard tags and they are not required
// by configuration.
type Heads struct {
	Observed   Head
	Safe       *Head
	Finalized  *Head
	ObservedAt time.Time
}

// BlockHeader is the contents-free block identity used for checkpoint
// provisioning and reorg ancestry walks. Those paths must not fetch every
// transaction's contents merely to compare a block hash.
type BlockHeader struct {
	Position   uint64
	Hash       string
	ParentHash string
	BlockTime  time.Time
}

// BlockEnvelope is a complete node observation for one block. A scanner may
// advance its checkpoint only after every observation has been decoded and the
// envelope has committed atomically with the checkpoint.
type BlockEnvelope[O any] struct {
	Position     uint64
	Hash         string
	ParentHash   string
	BlockTime    time.Time
	Observations []O
}

// Header is the envelope's block identity without its contents. Block-row
// persistence needs only this, which is what keeps that path free of the
// chain-specific observation type.
func (e BlockEnvelope[O]) Header() BlockHeader {
	return BlockHeader{
		Position: e.Position, Hash: e.Hash,
		ParentHash: e.ParentHash, BlockTime: e.BlockTime,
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

// Event is a source- and network-independent canonical event. Blockchain,
// source, finality, allowlist revision, and block-row identity are persistence
// concerns and intentionally are not part of this pure output.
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
// contract. observationPrefix identifies the concrete node/provider record;
// canonical monetary identity remains EventKey and is source-independent.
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
	fee, err := cloneExactAmount(decoded.Fee)
	if err != nil {
		return canonical.Transaction{}, fmt.Errorf("copy transaction fee: %w", err)
	}

	succeeded := decoded.Succeeded
	transaction := canonical.Transaction{
		TxHash: decoded.TxHash,
		Block: canonical.BlockReference{
			ID:       cloneUUID(blockID),
			Position: int64(decoded.BlockNumber),
			Hash:     decoded.BlockHash,
		},
		TransactionIndex: int64(decoded.TransactionIndex),
		SenderAddress:    stringPointer(decoded.SenderAddress),
		RecipientAddress: cloneString(decoded.RecipientAddress),
		Fee:              fee,
		RawFee:           cloneString(decoded.RawFee),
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
			EventTime:      cloneTime(eventTime),
			Metadata:       eventMetadata,
			Effects:        make([]canonical.Effect, 0, len(decodedEvent.Effects)),
		}
		for _, decodedEffect := range decodedEvent.Effects {
			effectAmount, amountErr := ledger.ParseExactAmount(decodedEffect.Amount.String())
			if amountErr != nil {
				return canonical.Transaction{}, fmt.Errorf("copy effect %s amount: %w", decodedEffect.EffectKey, amountErr)
			}
			event.Effects = append(event.Effects, canonical.Effect{
				EffectKey:    decodedEffect.EffectKey,
				EffectIndex:  decodedEffect.EffectIndex,
				ChainAssetID: decodedEffect.ChainAssetID,
				Address:      decodedEffect.Address,
				Amount:       effectAmount,
				RawAmount:    decodedEffect.RawAmount,
				Kind:         decodedEffect.Kind,
				Metadata:     append(json.RawMessage(nil), emptyMetadata...),
			})
		}
		transaction.Events = append(transaction.Events, event)
	}
	return transaction, nil
}

// canonicalEventMetadata carries the contract identity of a token event. Both
// fields are optional: a native transfer has neither, and every contract-event
// chain the runtime targets reports both.
func canonicalEventMetadata(event Event) (json.RawMessage, error) {
	metadata := struct {
		ContractAddress *string `json:"contract_address,omitempty"`
		LogIndex        *uint64 `json:"log_index,omitempty"`
	}{
		ContractAddress: cloneString(event.ContractAddress),
		LogIndex:        cloneUint64(event.LogIndex),
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode canonical event metadata: %w", err)
	}
	return encoded, nil
}

func cloneUUID(value *uuid.UUID) *uuid.UUID {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

// stringPointer maps a decoder's plain string onto a nullable column, treating
// the empty string as ABSENT rather than as a value.
//
// This matters for chains with no single sender. chain_transactions.sender_address
// is nullable but CHECK-constrained to `IS NULL OR btrim(...) <> ”`, so a
// pointer to "" is refused outright. A Bitcoin transaction has N inputs and no
// sender at all; before this it could not say so, because DecodedTransaction
// carries SenderAddress as a plain string and every value became a non-nil
// pointer.
//
// This is a no-op for the account-model decoders: an empty sender would already
// have been refused by that CHECK, so none of them can be emitting one.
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

func cloneUint64(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
}

func cloneExactAmount(value *ledger.ExactAmount) (*ledger.ExactAmount, error) {
	if value == nil {
		return nil, nil
	}
	copy, err := ledger.ParseExactAmount(value.String())
	if err != nil {
		return nil, err
	}
	return &copy, nil
}
