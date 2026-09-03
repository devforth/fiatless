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
// bytes. It is deliberately an ERROR rather than a rejection: see
// broadcastXRPLSweep for why an XRPL refusal is not proof of a non-send.
var ErrXRPLSweepBroadcastRefused = errors.New("XRPL network refused the sweep broadcast")

// XRPLSweepBroadcaster is the one capability XRPLSweepRPC deliberately lacks,
// for the reason TronSweepBroadcaster's doc states once: keeping submit on a
// separate interface stops a balance or reserve read from broadcasting even by
// mistake. *xrploutbound.NodeRPC satisfies both, which is fine: the split is at
// the call site, not at the implementation.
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

// XRPLSweepWorker drives one XRPL network through the whole consolidation
// lane. See TronSweepWorker for why it embeds chainSweepWorker rather than
// reusing TronSweepWorker, SolanaSweepWorker or SweepWorker: SweepWorkerNode is
// stated in go-ethereum types, and there is no XRPL value to put in any of
// them.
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
	// Both network views must name the same network. They are separate values
	// so each can be constructed where its own evidence lives, but a worker
	// that observed one network and planned against another would quote a fee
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
		// The store decides which family it can sign for, and a store built for
		// another one would take leases here and refuse every signature -- a
		// lane that runs its whole schedule and consolidates nothing.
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

// xrplSweepStandards is the one asset standard this lane can consolidate.
//
// 'xrpl_issued' is deliberately absent, and it is a SCALE problem rather than a
// policy one: migration 92 requires every XRPL issued asset to be amount_model
// 'xrpl_decimal' with decimals NULL, while every selector in this package
// requires 'atomic_integer' with decimals BETWEEN 0 AND 255. An issued currency
// therefore cannot be enrolled as a sweep item at all, and listing the standard
// here would only make the lane open sessions that can never produce an item.
var xrplSweepStandards = []models.AssetStandard{models.AssetStandardNative}

// Namespace, Standards, reserve, prepare and broadcast are XRPLSweepWorker's
// implementation of chainLane.

func (w *XRPLSweepWorker) Namespace() string { return XRPLProfile.Namespace }

func (w *XRPLSweepWorker) Standards() []models.AssetStandard { return xrplSweepStandards }

// provesExpiryUnsent is false: the sidecar records last_ledger_sequence, which
// the scanner's validated-ledger position could prove against, but migration
// 8's no-send proof reads only Tron's expiration.
func (w *XRPLSweepWorker) provesExpiryUnsent() bool { return false }

// reserve is XRPL's ReserveNext body. Unlike Tron and Solana it does not go
// through a shared observeForStandard: XRPL's plan needs the account reserve
// alongside the balance, so ObserveXRPLNativeBalance is called directly here
// rather than through a dispatcher built for a return type that has no room
// for reserve evidence.
func (w *XRPLSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	if candidate.Standard != models.AssetStandardNative {
		// The selector already filters to the one standard, so reaching here
		// means an asset changed standard under a running session. Refusing is
		// the only safe answer: every downstream path assumes XRP.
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

// broadcastXRPLSweep submits the exact persisted bytes.
//
// # Why anything but an accepted submit is an ERROR
//
// BroadcastInitial records a returned error as AMBIGUOUS rather than rejected,
// and on this lane that is the honest classification for everything except a
// clean accept. classifyEngineResult already folds tefALREADY and tefPAST_SEQ
// into ambiguous precisely because our own hash may be in a ledger right now,
// and a tec* result means the transaction IS in a validated ledger with its fee
// burned.
//
// The remaining class -- tem* and the malformed tef* siblings -- genuinely never
// applied, so treating it as ambiguous is conservative rather than correct: the
// fee hold stays until something proves the absence. That is the same cost the
// missing expired-unsent exit already imposes on this family, and it is why the
// lane refuses to compose on mainnet. Narrowing it before that exit exists would
// buy nothing, because there is no path out of `broadcast` for a rejected XRPL
// sweep either.
//
// The reference returned is the hash from OUR OWN BYTES, never the node's echo
// converted blindly: rippled answers in uppercase bare hex and this deployment
// stores one spelling. The node's answer is still used -- it is compared, and a
// disagreement is a refusal, because a node that accepted different bytes than
// the ones we hold is a node whose answer we cannot settle against.
func (w *XRPLSweepWorker) broadcastXRPLSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	// Uppercase hex, which is the form rippled's own tooling produces. The node
	// accepts either, and matching the SDK keeps a submitted blob byte-identical
	// to one the withdrawal lane would send for the same transaction.
	outcome, reported, err := w.broadcaster.Submit(
		ctx, strings.ToUpper(hex.EncodeToString(wire)),
	)
	if err != nil {
		return "", err
	}
	if outcome != xrploutbound.SendAccepted {
		return "", fmt.Errorf("%w: %s", ErrXRPLSweepBroadcastRefused, outcome)
	}
	// An empty hash is the arm where the node accepted without echoing an id. Our
	// own hash is the right answer there, and it is the same hash the ledger
	// carries, because it is a hash of the bytes the node was given.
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
