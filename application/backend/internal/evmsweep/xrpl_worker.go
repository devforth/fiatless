package evmsweep

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

// ErrXRPLSweepBroadcastRefused reports a network that did not accept the
// bytes. It is an error, not a rejection: see broadcastXRPLSweep.
var ErrXRPLSweepBroadcastRefused = errors.New("XRPL network refused the sweep broadcast")

// XRPLSweepBroadcaster is the one capability XRPLSweepRPC lacks, so a balance
// or reserve read cannot broadcast even by mistake; *xrploutbound.NodeRPC
// satisfies both.
type XRPLSweepBroadcaster interface {
	Submit(ctx context.Context, blob string) (xrploutbound.SendOutcome, string, error)
}

type XRPLSweepWorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

// XRPLSweepWorker drives one XRPL network through the consolidation lane. It
// embeds chainSweepWorker rather than reusing SweepWorker, whose
// SweepWorkerNode is stated in go-ethereum types.
type XRPLSweepWorker struct {
	chainSweepWorker

	observation XRPLObservationNetwork
	planning    XRPLPlanningNetwork
	broadcaster XRPLSweepBroadcaster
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
	// Both views must name the same network, or the worker would quote a fee
	// for a chain the transaction is never broadcast to.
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
		// A store built for another family would take leases and refuse every
		// signature: a lane that consolidates nothing.
		return nil, ErrInvalidSweepWorker
	}
	worker := &XRPLSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster,
	}
	inner, err := newChainSweepWorker(
		store, executions, XRPLProfile, observation.blockchainID, worker,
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

func (w XRPLSweepWorker) String() string { return "<XRPL sweep worker>" }

func (w XRPLSweepWorker) GoString() string { return w.String() }

// xrplSweepStandards is the one standard this lane can consolidate. An issued
// currency is amount_model 'xrpl_decimal' with NULL decimals, which no sweep
// selector admits, so it cannot be enrolled as a sweep item at all.
var xrplSweepStandards = []models.AssetStandard{models.AssetStandardNative}

// Namespace, Standards, reserve, prepare and broadcast are XRPLSweepWorker's
// implementation of chainLane.

func (w *XRPLSweepWorker) Namespace() string { return XRPLProfile.Namespace }

func (w *XRPLSweepWorker) Standards() []models.AssetStandard { return xrplSweepStandards }

// provesExpiryUnsent is false: the sidecar records last_ledger_sequence, but
// the schema's no-send proof reads only Tron's expiration.
func (w *XRPLSweepWorker) provesExpiryUnsent() bool { return false }

// reserve calls ObserveXRPLNativeBalance directly: the plan needs the account
// reserve beside the balance.
func (w *XRPLSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	if candidate.Standard != models.AssetStandardNative {
		// The selector filters to one standard; reaching here means an asset
		// changed standard under a running session.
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

// broadcastXRPLSweep submits the exact persisted bytes. Anything but a clean
// accept is an error, which BroadcastInitial records as ambiguous:
// classifyEngineResult already folds tefALREADY and tefPAST_SEQ there because
// our own hash may be in a ledger, and a tec* result means the fee is burned
// in a validated ledger. tem* and malformed tef* never applied, but with no
// expired-unsent exit on this family there is no path out of `broadcast` for
// a rejection either, so the fee hold stays until something proves the
// absence. The returned reference is the hash of our own bytes; the node's
// echo is compared, and a disagreement is a refusal.
func (w *XRPLSweepWorker) broadcastXRPLSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	// Uppercase hex, the form rippled's own tooling produces.
	outcome, reported, err := w.broadcaster.Submit(
		ctx, strings.ToUpper(hex.EncodeToString(wire)),
	)
	if err != nil {
		return "", err
	}
	if outcome != xrploutbound.SendAccepted {
		return "", fmt.Errorf("%w: %s", ErrXRPLSweepBroadcastRefused, outcome)
	}
	// An accept without an echoed id: our own hash is the ledger's hash.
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
