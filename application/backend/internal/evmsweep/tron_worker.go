package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"fiatless/internal/applog"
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
	// Tokens whose treasury probe went unanswered, warned once until it answers.
	unansweredProbes *sync.Map
	// Tokens whose sweeps wait on the fee limit, warned once until one plans.
	feeLimitWaits *sync.Map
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
		observation: observation, planning: planning, broadcaster: broadcaster, unansweredProbes: new(sync.Map),
		feeLimitWaits: new(sync.Map),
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
	if errors.Is(err, ErrTronTokenLegOverTheFeeLimit) {
		// Named once a wait, as the token's payouts are; its other items need as much, so the pass moves past it.
		if _, waiting := w.feeLimitWaits.LoadOrStore(candidate.ChainAssetID, struct{}{}); !waiting {
			applog.L().Warn("a Tron token's sweeps wait, unplanned and uncharged: their fee limit passes "+
				"TRON_OUTBOUND_FEE_LIMIT_SUN at today's energy price; they plan once the price falls, or raise the "+
				"limit as for its payouts (PayoutsOverTheFeeLimit in docs/runbooks/lane-backlog-alerts.md)",
				"network_id", w.planning.blockchainID, "asset_id", candidate.ChainAssetID)
		}
		return errAssetSitsThePassOut
	}
	if err == nil {
		w.feeLimitWaits.Delete(candidate.ChainAssetID)
	}
	return err
}

func (w *TronSweepWorker) prepare(
	ctx context.Context, lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	// Every leg signs on a fresh look at its wallet: a token leg after its top-up, a first leg whose plan has aged.
	if _, err := w.observeForStandard(ctx, sweepReservationCandidate{
		ItemID: lease.ItemID, Standard: legStandard(lease.Kind, models.AssetStandardTronTRC20),
	}); err != nil {
		return nil, err
	}
	return w.executions.PrepareTronSignedAttempt(ctx, lease, w.planning)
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
