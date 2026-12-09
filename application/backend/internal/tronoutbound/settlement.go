package tronoutbound

import (
	"context"
	"errors"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

var ErrNothingToSettle = outbound.ErrNothingToSettle

// The fee posts at what the scanner recorded, not the ceiling held. A REVERT or OUT_OF_ENERGY
// result was included and charged: the fee posts, the principal is released, the withdrawal fails.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	// A block is not final on Tron: a payout says confirming from its inclusion until it settles at the depth.
	if err := s.lane.LinkIncluded(ctx); err != nil {
		return err
	}
	return s.lane.SettleNext(ctx, owner,
		"the Tron transaction was included but its contract result was not SUCCESS")
}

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
