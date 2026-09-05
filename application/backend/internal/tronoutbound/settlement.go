package tronoutbound

import (
	"context"
	"errors"

	"fiatless/internal/outbound"
)

// ErrNothingToSettle is the ordinary idle outcome.
var ErrNothingToSettle = outbound.ErrNothingToSettle

// SettleNext posts the ledger side of one settled Tron withdrawal. The txid is
// a sufficient key because at most one intent per withdrawal is ever live. The
// fee posts at what the scanner recorded, not the ceiling held. A REVERT or
// OUT_OF_ENERGY result was included and charged: the fee posts, the principal
// is released, and the withdrawal fails terminally.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.SettleNext(ctx, owner,
		"the Tron transaction was included but its contract result was not SUCCESS")
}

// SettleNext is the worker's settlement step; nothing-to-settle is the idle
// outcome, not a fault.
func (w *Worker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrNothingToSettle) {
		return nil
	}
	return err
}
