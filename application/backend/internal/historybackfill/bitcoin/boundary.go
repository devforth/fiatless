package bitcoin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// frozenBoundary is the checkpoint identity frozen inside the wallet-allocation
// transaction. It is the contract that lets history and live scanning meet
// exactly once: history imports at or below Position, live owns Position+1
// onwards.
type frozenBoundary struct {
	Position          int64     `json:"position"`
	BlockHash         string    `json:"block_hash"`
	CheckpointID      uuid.UUID `json:"checkpoint_id"`
	CheckpointVersion int64     `json:"checkpoint_version"`
	CheckpointStream  string    `json:"checkpoint_stream"`
}

// parseBoundary refuses anything it does not fully recognise.
//
// DisallowUnknownFields and the trailing-JSON check are both deliberate: this
// object was written by the chain scanner and is read here, and a field that
// silently decodes to its zero value would move the boundary. A Position of 0
// read from a misspelled key means "import nothing", which looks exactly like a
// wallet with no history.
func parseBoundary(raw json.RawMessage) (frozenBoundary, error) {
	var boundary frozenBoundary
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&boundary); err != nil {
		return frozenBoundary{}, fmt.Errorf("decode frozen boundary: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return frozenBoundary{}, errors.New("frozen boundary contains trailing JSON")
	}
	if boundary.Position < 0 || boundary.CheckpointID == uuid.Nil ||
		boundary.CheckpointVersion <= 0 {
		return frozenBoundary{}, errors.New("frozen boundary identity is invalid")
	}
	// The stream is checked because a boundary frozen by another chain's scanner
	// would carry a position from a different height space entirely.
	if boundary.CheckpointStream != bitcoinlive.Stream {
		return frozenBoundary{}, fmt.Errorf(
			"frozen boundary belongs to stream %q, not %q",
			boundary.CheckpointStream, bitcoinlive.Stream)
	}
	if strings.TrimSpace(boundary.BlockHash) == "" {
		return frozenBoundary{}, errors.New("frozen boundary has no block hash")
	}
	return boundary, nil
}

// newBatch wraps imported transactions in the envelope the shared canonical
// writer commits.
//
// Source is `indexer` and Finality is `provisional` — the same values every
// other history adapter uses. History never promotes anything to confirmed: the
// confirmation worker owns that transition for imported and live rows alike, so
// an import cannot shortcut the one authority that settles money. On Bitcoin
// that boundary carries extra weight, because internal/bitcoinutxo materialises
// an outpoint only from a CONFIRMED transaction: an import that could confirm
// itself could mint a spendable coin from an address index's say-so.
func newBatch(
	job historybackfill.Job,
	boundary frozenBoundary,
	transactions []canonical.Transaction,
	observedAt time.Time,
) (canonical.Batch, error) {
	if observedAt.IsZero() {
		return canonical.Batch{}, errors.New("history observation time is missing")
	}
	metadata, err := json.Marshal(struct {
		Stream         string `json:"stream"`
		FrozenPosition int64  `json:"frozen_position"`
	}{Stream: job.Stream, FrozenPosition: boundary.Position})
	if err != nil {
		return canonical.Batch{}, err
	}
	return canonical.Batch{
		BlockchainID: job.BlockchainID, AllowlistRevision: job.AllowlistRevision,
		Source: models.ChainEventSourceIndexer, Provider: ProviderEsplora,
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: observedAt.UTC(), ObservationMeta: metadata, Transactions: transactions,
	}, nil
}
