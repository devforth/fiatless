package evmsweep

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// ErrTronSweepBroadcastRefused reports a node that definitively refused the
// bytes. An error, not a rejection: see broadcastTronSweep.
var ErrTronSweepBroadcastRefused = errors.New("Tron node refused the sweep broadcast")

// TronSweepBroadcaster is the one capability TronSweepRPC lacks: keeping send
// on a separate interface means a fee quote or balance read cannot broadcast
// even by mistake, and the type system says so. SolanaSweepBroadcaster and
// XRPLSweepBroadcaster exist for the same reason; the three cannot be one
// because each chain's client accepts and returns a different shape.
type TronSweepBroadcaster interface {
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
}

// TronSweepWorkerConfig is WorkerConfig under the name this chain's task
// config, callers and tests already spell. The two structs were field-for-field
// identical, and the alias keeps the name without a second definition to keep
// in step.
type TronSweepWorkerConfig = WorkerConfig

// TronSweepWorker drives one Tron network through the whole sweep lane. It
// embeds chainSweepWorker for everything shared and supplies the Tron-shaped
// operations. Unlike EVM's SweepWorker, it needs no node-side reconciliation:
// Tron's expiration is inside the signed bytes, so once it passes,
// non-inclusion is a proof and TerminaliseExpired settles without a node call.
type TronSweepWorker struct {
	chainSweepWorker

	observation TronObservationNetwork
	planning    TronPlanningNetwork
	broadcaster TronSweepBroadcaster
}

func NewTronSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation TronObservationNetwork,
	planning TronPlanningNetwork,
	broadcaster TronSweepBroadcaster,
	config TronSweepWorkerConfig,
) (*TronSweepWorker, error) {
	if nilInterface(broadcaster) {
		return nil, ErrInvalidSweepWorker
	}
	// Both network views must name the same blockchain, or a fee is quoted on
	// the wrong chain's prices.
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidSweepWorker
	}
	if !validTronReservationNetwork(planning) {
		return nil, ErrInvalidSweepWorker
	}
	if executions == nil || nilInterface(executions.tronResolver) {
		// A store built for another family would take leases and refuse every
		// signature: a lane that consolidates nothing.
		return nil, ErrInvalidSweepWorker
	}
	worker := &TronSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster,
	}
	inner, err := newChainSweepWorker(
		store, executions, TronProfile, observation.blockchainID, worker, config,
	)
	if err != nil {
		return nil, err
	}
	worker.chainSweepWorker = *inner
	return worker, nil
}

func (w TronSweepWorker) String() string { return "<Tron sweep worker>" }

func (w TronSweepWorker) GoString() string { return w.String() }

// Namespace, Standards, reserve, prepare and broadcast are TronSweepWorker's
// implementation of chainLane.

func (w *TronSweepWorker) Namespace() string { return TronProfile.Namespace }

func (w *TronSweepWorker) Standards() []models.AssetStandard { return tronSweepStandards }

// reserve is Tron's ReserveNext body: observe the standard the item carries,
// then reserve the matching plan.
func (w *TronSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	observationID, err := w.observeForStandard(ctx, candidate)
	if err != nil {
		return err
	}
	planningContext, cancelPlanning := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancelPlanning()
	request := ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observationID,
		ReservationToken: w.reservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}
	if candidate.Standard == models.AssetStandardNative {
		_, _, err = w.store.ReserveLatestTronNativePlan(planningContext, request, w.planning)
	} else {
		_, _, err = w.store.ReserveLatestTronTRC20Plan(planningContext, request, w.planning)
	}
	return err
}

func (w *TronSweepWorker) prepare(
	ctx context.Context, lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	if err := w.reobserveDependentTokenLeg(ctx, lease); err != nil {
		return nil, err
	}
	return w.executions.PrepareTronSignedAttempt(ctx, lease, w.planning)
}

// reobserveDependentTokenLeg re-reads the source wallet's balances before the
// second leg of a two-leg TRC-20 sweep is signed. The top-up it depends on has
// confirmed, so the wallet's TRX has changed, and
// validateDependentTokenLegEvidence refuses to sign a token leg against the
// plan's own observation. The EVM worker does the same; a lane that skipped it
// signed the token leg and had the broadcast re-proof refuse it, with the
// treasury's TRX already delivered into the deposit wallet.
func (w *TronSweepWorker) reobserveDependentTokenLeg(
	ctx context.Context, lease PreparationLease,
) error {
	if lease.Kind != "token_transfer" || lease.LegOrdinal == 0 {
		return nil
	}
	observationContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancel()
	observation, _, err := w.store.ObserveTronTRC20Balances(
		observationContext, lease.ItemID, w.observation,
	)
	if err != nil {
		return err
	}
	if observation.ID == uuid.Nil {
		return ErrTronTRC20ObservationNode
	}
	return nil
}

func (w *TronSweepWorker) broadcast(
	ctx context.Context, wire []byte, expectedHash string,
) (string, error) {
	return w.broadcastTronSweep(ctx, wire, expectedHash)
}

// broadcastTronSweep sends the exact persisted bytes. A definite node refusal is
// returned as an error, which BroadcastInitial records as ambiguous: Tron's
// refusal codes include DUP_TRANSACTION_ERROR, which means the transaction was
// already accepted, and treating a refusal as a non-send would release the hold
// while the transfer was confirming. The expiration resolves the ambiguity.
func (w *TronSweepWorker) broadcastTronSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	accepted, code, err := w.broadcaster.BroadcastRaw(ctx, wire)
	if err != nil {
		return "", err
	}
	if !accepted {
		return "", fmt.Errorf("%w: %s", ErrTronSweepBroadcastRefused, code)
	}
	// Tron's reply carries a result code, not a hash; the id is the hash of the
	// body we signed.
	return expectedHash, nil
}

func (w *TronSweepWorker) observeForStandard(
	ctx context.Context,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	return observeItemForStandard(ctx, w.nodeTimeout, candidate,
		"a Tron sweep item", models.AssetStandardTronTRC20,
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.store.ObserveTronNativeBalance(
				ctx, itemID, w.observation,
			)
			return observedItemID(observation.ID, err, ErrTronObservationNode)
		},
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.store.ObserveTronTRC20Balances(
				ctx, itemID, w.observation,
			)
			return observedItemID(observation.ID, err, ErrTronTRC20ObservationNode)
		},
	)
}

// tronSweepStandards are the two asset standards the Tron lane can sweep.
var tronSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardTronTRC20,
}
