package evmsweep

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

var ErrSolanaSweepBroadcastRefused = errors.New("Solana cluster refused the sweep broadcast")

// Kept out of SolanaSweepRPC so an observation or planning path cannot broadcast.
type SolanaSweepBroadcaster interface {
	Send(ctx context.Context, encoded string) (solanaoutbound.SendOutcome, string, error)
}

type SolanaSweepWorkerConfig = WorkerConfig

type SolanaSweepWorker struct {
	chainSweepWorker

	observation SolanaObservationNetwork
	planning    SolanaPlanningNetwork
	broadcaster SolanaSweepBroadcaster
	// Assets whose sweeps wait on the fee payer, warned once until it can pay.
	feePayerShortAssets *sync.Map
}

func NewSolanaSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation SolanaObservationNetwork,
	planning SolanaPlanningNetwork,
	broadcaster SolanaSweepBroadcaster,
	config SolanaSweepWorkerConfig,
) (*SolanaSweepWorker, error) {
	if nilInterface(broadcaster) {
		return nil, ErrInvalidSweepWorker
	}
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidSweepWorker
	}
	if !validSolanaReservationNetwork(planning) {
		return nil, ErrInvalidSweepWorker
	}
	if executions == nil || nilInterface(executions.solanaResolver) {
		return nil, ErrInvalidSweepWorker
	}
	worker := &SolanaSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster, feePayerShortAssets: new(sync.Map),
	}
	inner, err := newChainSweepWorker(
		store, executions, SolanaProfile, observation.blockchainID, worker, config,
	)
	if err != nil {
		return nil, err
	}
	worker.chainSweepWorker = *inner
	return worker, nil
}

func (w SolanaSweepWorker) String() string { return "<Solana sweep worker>" }

func (w SolanaSweepWorker) GoString() string { return w.String() }

// No Token-2022: transfer hooks and fees make the amount received differ from the amount sent.
var solanaSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardSolanaSPL,
}

func (w *SolanaSweepWorker) Namespace() string { return SolanaProfile.Namespace }

func (w *SolanaSweepWorker) Standards() []models.AssetStandard { return solanaSweepStandards }

func (w *SolanaSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	short, err := w.feePayerShort(ctx, candidate)
	if err != nil {
		return err
	}
	if short {
		return errAssetSitsThePassOut
	}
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
		_, _, err = w.store.ReserveLatestSolanaNativePlan(planningContext, request, w.planning)
	} else {
		_, _, err = w.store.ReserveLatestSolanaSPLPlan(planningContext, request, w.planning)
	}
	return err
}

func (w *SolanaSweepWorker) prepare(
	ctx context.Context, lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	return w.executions.PrepareSolanaSignedAttempt(ctx, lease, w.planning)
}

func (w *SolanaSweepWorker) broadcast(
	ctx context.Context, wire []byte, expectedHash string,
) (string, error) {
	return w.broadcastSolanaSweep(ctx, wire, expectedHash)
}

// Anything but a clean accept is recorded as ambiguous: a preflight failure looks like a lost connection.
func (w *SolanaSweepWorker) broadcastSolanaSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	outcome, signature, err := w.broadcaster.Send(
		ctx, base64.StdEncoding.EncodeToString(wire),
	)
	if err != nil {
		return "", err
	}
	if outcome != solanaoutbound.SendAccepted {
		return "", fmt.Errorf("%w: %s", ErrSolanaSweepBroadcastRefused, outcome)
	}
	// An empty signature means "already processed": our own hash is the one that landed.
	if signature == "" {
		return expectedHash, nil
	}
	decoded, err := solana.SignatureFromBase58(signature)
	if err != nil {
		return "", fmt.Errorf(
			"%w: the cluster returned an unreadable signature", ErrSolanaSweepBroadcastRefused,
		)
	}
	if reported := "0x" + hex.EncodeToString(decoded[:]); reported != expectedHash {
		return "", fmt.Errorf(
			"%w: the cluster accepted %s but this lane signed %s",
			ErrSolanaSweepBroadcastRefused, reported, expectedHash,
		)
	}
	return expectedHash, nil
}

func (w *SolanaSweepWorker) observeForStandard(
	ctx context.Context,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	return observeItemForStandard(ctx, w.nodeTimeout, candidate,
		"a Solana sweep item", models.AssetStandardSolanaSPL,
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.store.ObserveSolanaNativeBalance(
				ctx, itemID, w.observation,
			)
			return observedItemID(observation.ID, err, ErrSolanaObservationNode)
		},
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.store.ObserveSolanaSPLBalances(
				ctx, itemID, w.observation,
			)
			return observedItemID(observation.ID, err, ErrSolanaObservationNode)
		},
	)
}
