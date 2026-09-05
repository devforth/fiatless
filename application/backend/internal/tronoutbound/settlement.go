package tronoutbound

import (
	"context"
	"errors"

	"fiatless/internal/outbound"
)

// ErrNothingToSettle is the ordinary idle outcome.
var ErrNothingToSettle = outbound.ErrNothingToSettle

// SettleNext posts the ledger side of one settled Tron withdrawal.
//
// The txid is a sufficient key here, unlike on Bitcoin: Tron refuses a second
// signing while the first can still be included, so at most one intent per
// withdrawal is ever live and the hash it carries is the only transaction that
// can land. The network fee is posted at the fee the SCANNER recorded, not at
// the ceiling that was held — Tron charges bandwidth and energy against what a
// transaction actually consumed, and the difference belongs to the project. A
// contractRet of REVERT or OUT_OF_ENERGY is a transaction that was included,
// charged for, and delivered nothing: the fee posts, the principal is released,
// and the withdrawal is failed terminally, because a reverting transfer usually
// cannot succeed on a retry either and re-signing would burn a second fee to
// reach the same result.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.SettleNext(ctx, owner,
		"the Tron transaction was included but its contract result was not SUCCESS")
}

// SettleNext is the worker's settlement step. Nothing-to-settle is the ordinary
// idle outcome, not a fault, so it is absorbed here rather than logged as an
// error on every quiet cycle.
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
