package evmsweep

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

// ErrSolanaSweepBroadcastRefused reports a cluster that did not accept the
// bytes. An error, not a rejection: see broadcastSolanaSweep.
var ErrSolanaSweepBroadcastRefused = errors.New("Solana cluster refused the sweep broadcast")

// SolanaSweepBroadcaster is the one capability SolanaSweepRPC lacks, so an
// observation or planning path cannot broadcast; see TronSweepBroadcaster.
type SolanaSweepBroadcaster interface {
	Send(ctx context.Context, encoded string) (solanaoutbound.SendOutcome, string, error)
}

type SolanaSweepWorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

// SolanaSweepWorker drives one Solana cluster through the whole consolidation
// lane; see TronSweepWorker for why it embeds chainSweepWorker.
type SolanaSweepWorker struct {
	chainSweepWorker

	observation SolanaObservationNetwork
	planning    SolanaPlanningNetwork
	broadcaster SolanaSweepBroadcaster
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
	// Both network views must name the same cluster, or a fee is quoted for a
	// chain the transaction never reaches.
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
		// A store built for another family would take leases here and refuse
		// every signature: a lane that runs and consolidates nothing.
		return nil, ErrInvalidSweepWorker
	}
	worker := &SolanaSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster,
	}
	inner, err := newChainSweepWorker(
		store, executions, SolanaProfile, observation.blockchainID, worker,
		WorkerConfig{
			Owner: config.Owner, LeaseDuration: config.LeaseDuration,
			PlanningPageSize: config.PlanningPageSize, NodeTimeout: config.NodeTimeout,
			BroadcastTimeout: config.BroadcastTimeout,
		},
	)
	if err != nil {
		return nil, err
	}
	worker.chainSweepWorker = *inner
	return worker, nil
}

func (w SolanaSweepWorker) String() string { return "<Solana sweep worker>" }

func (w SolanaSweepWorker) GoString() string { return w.String() }

// solanaSweepStandards are the two asset standards this lane can consolidate.
// Token-2022 is absent: transfer hooks and fees mean the amount that arrives is
// not the amount sent, and sweepableStandards refuses it by name.
var solanaSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardSolanaSPL,
}

// Namespace, Standards, reserve, prepare and broadcast are SolanaSweepWorker's
// implementation of chainLane.

func (w *SolanaSweepWorker) Namespace() string { return SolanaProfile.Namespace }

func (w *SolanaSweepWorker) Standards() []models.AssetStandard { return solanaSweepStandards }

// provesExpiryUnsent is false: the sidecar records the blockhash horizon, but
// protect_evm_sweep_leg_execution reads only Tron's expiration and no column
// holds an observed cluster block height for it to compare against.
func (w *SolanaSweepWorker) provesExpiryUnsent() bool { return false }

// reserve is Solana's ReserveNext body: observe the standard the item carries,
// then reserve the matching plan. The standard comes from the session's chain
// asset; a SOL and an SPL consolidation of one address look alike otherwise.
func (w *SolanaSweepWorker) reserve(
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

// broadcastSolanaSweep sends the exact persisted bytes. Anything but a clean
// accept is an error, which BroadcastInitial records as ambiguous: a preflight
// failure and a lost connection look the same from outside, and "already
// processed" means the transaction is already in the ledger (NodeRPC.Send folds
// it into accepted). The hash returned is our own 0x-hex spelling; the node's
// base58 echo is compared, and a disagreement is a refusal.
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
	// An empty signature is the "already processed" arm; our own hash is right.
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

// observeForStandard reads the balances this item's plan is built from and
// returns the observation id; native and SPL observations live in different
// tables, so the id is the only shared return.
func (w *SolanaSweepWorker) observeForStandard(
	ctx context.Context,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	observationContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancel()

	if candidate.Standard == models.AssetStandardNative {
		observation, _, err := w.store.ObserveSolanaNativeBalance(
			observationContext, candidate.ItemID, w.observation,
		)
		if err != nil {
			return uuid.Nil, err
		}
		if observation.ID == uuid.Nil {
			return uuid.Nil, ErrSolanaObservationNode
		}
		return observation.ID, nil
	}
	if candidate.Standard != models.AssetStandardSolanaSPL {
		// The selector filters to these two, so an asset changed standard under
		// a running session. Refusing is the only safe answer.
		return uuid.Nil, fmt.Errorf(
			"%w: a Solana sweep item carries the unsupported standard %q",
			ErrPolicyDrift, candidate.Standard,
		)
	}
	observation, _, err := w.store.ObserveSolanaSPLBalances(
		observationContext, candidate.ItemID, w.observation,
	)
	if err != nil {
		return uuid.Nil, err
	}
	if observation.ID == uuid.Nil {
		return uuid.Nil, ErrSolanaObservationNode
	}
	return observation.ID, nil
}
