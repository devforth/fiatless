package evmsweep

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

var ErrXRPLSweepBroadcastRefused = errors.New("XRPL network refused the sweep broadcast")

// Kept out of XRPLSweepRPC so a balance or reserve read cannot broadcast by mistake.
type XRPLSweepBroadcaster interface {
	Submit(ctx context.Context, blob string) (xrploutbound.SendOutcome, string, error)
}

type XRPLSweepWorkerConfig = WorkerConfig

type XRPLSweepWorker struct {
	chainSweepWorker

	observation XRPLObservationNetwork
	planning    XRPLPlanningNetwork
	broadcaster XRPLSweepBroadcaster
	// Per network, the treasury refusal last warned of.
	refusals *sync.Map
}

func NewXRPLSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation XRPLObservationNetwork,
	planning XRPLPlanningNetwork,
	broadcaster XRPLSweepBroadcaster,
	config XRPLSweepWorkerConfig,
) (*XRPLSweepWorker, error) {
	if nilInterface(broadcaster) {
		return nil, ErrInvalidSweepWorker
	}
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidSweepWorker
	}
	if !validXRPLReservationNetwork(planning) {
		return nil, ErrInvalidSweepWorker
	}
	if executions == nil || nilInterface(executions.xrplResolver) {
		return nil, ErrInvalidSweepWorker
	}
	worker := &XRPLSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster, refusals: new(sync.Map),
	}
	inner, err := newChainSweepWorker(
		store, executions, XRPLProfile, observation.blockchainID, worker, config,
	)
	if err != nil {
		return nil, err
	}
	worker.chainSweepWorker = *inner
	return worker, nil
}

func (w XRPLSweepWorker) String() string { return "<XRPL sweep worker>" }

func (w XRPLSweepWorker) GoString() string { return w.String() }

var xrplSweepStandards = []models.AssetStandard{models.AssetStandardNative}

func (w *XRPLSweepWorker) Namespace() string { return XRPLProfile.Namespace }

func (w *XRPLSweepWorker) Standards() []models.AssetStandard { return xrplSweepStandards }

func (w *XRPLSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	if candidate.Standard != models.AssetStandardNative {
		return fmt.Errorf(
			"%w: an XRPL sweep item carries the unsupported standard %q",
			ErrPolicyDrift, candidate.Standard,
		)
	}

	observationContext, cancelObservation := context.WithTimeout(ctx, w.nodeTimeout)
	observed, err := w.store.ObserveXRPLNativeBalance(
		observationContext, candidate.ItemID, w.observation,
	)
	cancelObservation()
	if err != nil {
		return err
	}
	if observed.Observation.ID == uuid.Nil {
		return ErrXRPLObservationNode
	}

	planningContext, cancelPlanning := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancelPlanning()
	// A plan that fails here fails the same way below, where the reservation names its error.
	plan, _, err := w.store.PlanXRPLNativeLeg(planningContext, candidate.ItemID, observed.Observation.ID, w.planning)
	if err == nil && plan.Outcome == models.EVMSweepNativePlanOutcomeTransfer {
		refused, err := w.treasuryRefuses(planningContext, plan, observed.BaseReserveDrops)
		if err != nil {
			return err
		}
		if refused {
			return ErrNoReservablePlan
		}
	}
	_, _, err = w.store.ReserveLatestXRPLNativePlan(planningContext, ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observed.Observation.ID,
		ReservationToken: w.reservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}, w.planning)
	return err
}

func (w *XRPLSweepWorker) prepare(
	ctx context.Context, lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	return w.executions.PrepareXRPLSignedAttempt(ctx, lease, w.planning)
}

func (w *XRPLSweepWorker) broadcast(
	ctx context.Context, wire []byte, expectedHash string,
) (string, error) {
	return w.broadcastXRPLSweep(ctx, wire, expectedHash)
}

// Anything but a clean accept is recorded as ambiguous, so the fee hold stays until absence is proven.
func (w *XRPLSweepWorker) broadcastXRPLSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	outcome, reported, err := w.broadcaster.Submit(
		ctx, strings.ToUpper(hex.EncodeToString(wire)),
	)
	if err != nil {
		return "", err
	}
	if outcome != xrploutbound.SendAccepted {
		return "", fmt.Errorf("%w: %s", ErrXRPLSweepBroadcastRefused, outcome)
	}
	if reported == "" {
		return expectedHash, nil
	}
	if normalized := xrploutbound.NormalizeHash(reported); normalized != expectedHash {
		return "", fmt.Errorf(
			"%w: the network accepted %s but this lane signed %s",
			ErrXRPLSweepBroadcastRefused, normalized, expectedHash,
		)
	}
	return expectedHash, nil
}
