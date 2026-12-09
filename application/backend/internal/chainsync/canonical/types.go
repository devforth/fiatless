// Package canonical persists chain events and effects; ownership is derived from DB state, not input.
package canonical

import (
	"encoding/json"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

// A history page spans many blocks, so block coordinates live on Transaction, not Batch.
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

// Live node adapters must set ID; history indexers must leave it nil (not authoritative).
type BlockReference struct {
	ID       *uuid.UUID
	Position int64
	Hash     string
}

// Fee and RawFee are both nil or both set; Succeeded is nil where the protocol has no outcome.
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

// EventKey and TxID must be source-independent; ObservationKey is provenance only.
type Event struct {
	EventKey       string
	TxID           string
	EventKind      string
	ObservationKey string
	EventTime      *time.Time
	Metadata       json.RawMessage
	Effects        []Effect
}

// RawAmount is atomic units, except XRPL issued currencies: an exact decimal.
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

type Result struct {
	TransactionsCreated int
	EventsCreated       int
	EffectsCreated      int
	ObservationsCreated int
	WalletEffects       int
	LedgerLinksCreated  int
}
