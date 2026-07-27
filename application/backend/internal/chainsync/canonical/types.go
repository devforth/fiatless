// Package canonical transactionally persists source-neutral chain events and
// signed exact effects. Inputs intentionally contain no wallet or project IDs:
// controlled ownership is derived from network-scoped database state.
package canonical

import (
	"encoding/json"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

// Batch is the smallest unit committed by the canonical writer. A history
// provider page may contain transactions from many blocks; block coordinates
// therefore live on Transaction rather than Batch.
type Batch struct {
	BlockchainID      uuid.UUID
	AllowlistRevision int64
	Source            models.ChainEventSource
	Provider          string
	Status            models.ChainEventStatus
	Finality          models.ChainFinality
	ObservedAt        time.Time
	ObservationMeta   json.RawMessage
	Transactions      []Transaction
}

// BlockReference is authoritative only when ID is present. Live node adapters
// must supply ID; historical indexers must leave it nil and provide only the
// provider-observed position/hash.
type BlockReference struct {
	ID       *uuid.UUID
	Position int64
	Hash     string
}

// Transaction is a protocol-neutral transaction envelope plus the canonical
// events decoded from it. Fee and RawFee are either both nil or both present.
// Succeeded is optional for protocols without a comparable execution result.
type Transaction struct {
	TxHash           string
	Block            BlockReference
	TransactionIndex int64
	SenderAddress    *string
	RecipientAddress *string
	Fee              *ledger.ExactAmount
	RawFee           *string
	Succeeded        *bool
	Metadata         json.RawMessage
	Events           []Event
}

// EventKey and TxID must be source-independent. ObservationKey is the stable
// provider/node identity used only for provenance replay fencing.
type Event struct {
	EventKey       string
	TxID           string
	EventKind      string
	ObservationKey string
	EventTime      *time.Time
	Metadata       json.RawMessage
	Effects        []Effect
}

// Effect is one stable signed ledger slot. Amount is the exact display value;
// RawAmount is the canonical chain representation (atomic integer for integer
// assets, exact decimal for XRPL issued currencies).
type Effect struct {
	EffectKey    string
	EffectIndex  int
	ChainAssetID uuid.UUID
	Address      string
	Amount       ledger.ExactAmount
	RawAmount    string
	Kind         models.ChainEffectKind
	Metadata     json.RawMessage
}

// Result reports rows newly materialized by a successful batch. Exact replays
// return zero creations while still refreshing/adding provenance observations.
type Result struct {
	TransactionsCreated int
	EventsCreated       int
	EffectsCreated      int
	ObservationsCreated int
	WalletEffects       int
	ProjectLinksCreated int
}
