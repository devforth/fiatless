package evmsweep

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var ErrTronSweepBroadcastRefused = errors.New("Tron node refused the sweep broadcast")

// Kept out of TronSweepRPC so a fee quote or balance read cannot broadcast by mistake.
type TronSweepBroadcaster interface {
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
}

type TronSweepWorkerConfig = WorkerConfig

// No node-side reconciliation: expiration is in the signed bytes, so non-inclusion after it is proof.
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

func (w *TronSweepWorker) Namespace() string { return TronProfile.Namespace }

func (w *TronSweepWorker) Standards() []models.AssetStandard { return tronSweepStandards }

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

// Re-observed because the confirmed top-up changed the wallet's TRX; stale evidence is refused at signing.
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

// A refusal stays ambiguous: DUP_TRANSACTION_ERROR means it was already accepted; expiry resolves it.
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
	// Tron's reply carries a result code, not a hash; the id is the hash of what we signed.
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

var tronSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardTronTRC20,
}
