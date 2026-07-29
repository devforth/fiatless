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

var (
	ErrInvalidXRPLSweepWorker = errors.New("invalid XRPL sweep worker configuration")
	// ErrXRPLSweepBroadcastRefused reports a network that did not accept the
	// bytes. It is deliberately an ERROR rather than a rejection: see
	// broadcastXRPLSweep for why an XRPL refusal is not proof of a non-send.
	ErrXRPLSweepBroadcastRefused = errors.New("XRPL network refused the sweep broadcast")
)

// XRPLSweepBroadcaster is the one capability XRPLSweepRPC deliberately lacks.
//
// Splitting it out is not ceremony. XRPLSweepRPC is the observation and planning
// view, used by paths that must never be able to move money -- a balance read, a
// reserve read. Keeping submit on a separate interface means those paths cannot
// broadcast even by mistake, and the type system says so rather than a comment.
// *xrploutbound.NodeRPC satisfies both, which is fine: the SPLIT is at the call
// site, not at the implementation.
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

// XRPLSweepWorker drives one XRPL network through the whole consolidation lane.
//
// It is a sibling of SweepWorker, TronSweepWorker and SolanaSweepWorker rather
// than a reuse of any of them, for one structural reason: SweepWorkerNode is
// stated in go-ethereum types -- common.Address, types.Header, a nonce -- and
// there is no XRPL value to put in any of them. What all four SHARE is
// everything durable: they call ClaimPreparation, BroadcastInitial,
// SettleNextCanonicalSweep and RecoverExpiredInitialBroadcastForNetworks, which
// are the paths that touch money and are therefore the paths that must not be
// duplicated.
type XRPLSweepWorker struct {
	store       *Store
	executions  *ExecutionStore
	observation XRPLObservationNetwork
	planning    XRPLPlanningNetwork
	broadcaster XRPLSweepBroadcaster

	blockchainID     uuid.UUID
	networkIDs       []uuid.UUID
	owner            string
	leaseDuration    time.Duration
	pageSize         int
	nodeTimeout      time.Duration
	broadcastTimeout time.Duration
}

func NewXRPLSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation XRPLObservationNetwork,
	planning XRPLPlanningNetwork,
	broadcaster XRPLSweepBroadcaster,
	config XRPLSweepWorkerConfig,
) (*XRPLSweepWorker, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	if store == nil || store.db == nil || executions == nil || executions.db == nil ||
		nilInterface(broadcaster) || config.Owner == "" || len(config.Owner) > 255 ||
		config.LeaseDuration.Microseconds() <= 0 ||
		config.LeaseDuration > maxExecutionLeaseDuration ||
		config.LeaseDuration <= sweepWorkerPersistenceMargin ||
		config.PlanningPageSize <= 0 || config.PlanningPageSize > maxPlanningPageSize ||
		config.NodeTimeout.Microseconds() <= 0 ||
		config.BroadcastTimeout.Microseconds() <= 0 ||
		config.NodeTimeout >= config.LeaseDuration-sweepWorkerPersistenceMargin ||
		config.BroadcastTimeout >= config.LeaseDuration-sweepWorkerPersistenceMargin {
		return nil, ErrInvalidXRPLSweepWorker
	}
	// Both network views must name the same network. They are separate values so
	// each can be constructed where its own evidence lives, but a worker that
	// observed one network and planned against another would quote a fee for a
	// chain the transaction is never broadcast to.
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidXRPLSweepWorker
	}
	if !validXRPLReservationNetwork(planning) {
		return nil, ErrInvalidXRPLSweepWorker
	}
	if nilInterface(executions.xrplResolver) {
		// The store decides which family it can sign for, and a store built for
		// another one would take leases here and refuse every signature -- a lane
		// that runs its whole schedule and consolidates nothing.
		return nil, ErrInvalidXRPLSweepWorker
	}
	return &XRPLSweepWorker{
		store: store, executions: executions,
		observation: observation, planning: planning, broadcaster: broadcaster,
		blockchainID:     observation.blockchainID,
		networkIDs:       []uuid.UUID{observation.blockchainID},
		owner:            config.Owner,
		leaseDuration:    config.LeaseDuration,
		pageSize:         config.PlanningPageSize,
		nodeTimeout:      config.NodeTimeout,
		broadcastTimeout: config.BroadcastTimeout,
	}, nil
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

// QueueXRPLSweepSessions closes every finished XRPL session and then opens one
// per project/asset holding consolidatable balances on this network.
//
// The completion call is not optional. sweepSessionCandidates requires
// `completed_at IS NULL` and migration 61 admits one open session per (project,
// blockchain, asset), so a lane that never wrote completed_at would enrol the
// wallets that existed at the first tick -- planning_cutoff_at is frozen at
// creation -- and every later deposit would be invisible to consolidation
// forever. That is exactly how the Tron lane shipped, and it looked FIXED,
// because the shared selector carried the right predicate and had no writer.
func (w *XRPLSweepWorker) QueueXRPLSweepSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	if _, err := w.store.CompleteFinishedSessions(ctx, w.networkIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, w.store.db, w.networkIDs, xrplSweepStandards,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, w.store, w.owner, candidates)
}

// PlanNext advances one planning session by one page. It makes no node request:
// enrolment reads deposit wallets, and every balance and reserve read happens
// later, per item, under that item's own freshness window.
func (w *XRPLSweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	lease, err := w.store.ClaimPlanningForNetworks(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoPlanningSession) || errors.Is(err, ErrPolicyUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	_, err = w.store.AdvancePlanningPage(ctx, *lease, w.pageSize)
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrPolicyDrift) {
		// Both are ordinary outcomes of a contended or drifting lane, and both
		// already recorded their own durable consequence. Returning them would make
		// a healthy lane log errors on every tick.
		return nil
	}
	return err
}

// ReserveNext takes one queued item through balance and reserve observation,
// planning and the fee hold.
//
// The three steps are one tick rather than three tasks because they are one
// freshness window: the observation, the reserve, the fee quote and the hold are
// all checked against a maximum age at commit, and spreading them across
// separately scheduled tasks would let an item sit between them until its own
// evidence expired.
func (w *XRPLSweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	candidate, found, err := nextReservableSweepItem(
		ctx, w.store.db, w.networkIDs, XRPLProfile.Namespace,
		xrplSweepStandards, w.nodeTimeout,
	)
	if err != nil || !found {
		return err
	}
	if candidate.Standard != models.AssetStandardNative {
		// The selector already filters to the one standard, so reaching here means
		// an asset changed standard under a running session. Refusing is the only
		// safe answer: every downstream path assumes XRP.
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
		ReservationToken: xrplSweepReservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}, w.planning)
	if errors.Is(err, ErrNoReservablePlan) {
		// The plan said do not consolidate -- a zero balance, or one that leaves
		// nothing above the reserve and the fee. The item is already durably
		// skipped by the planning write, so this is progress, not a failure.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier consolidation holds this address. Backing off
		// is the entire point of the lane mutex; the next tick picks another item.
		return nil
	}
	return err
}

// ProcessNext signs and broadcasts one reserved XRP consolidation.
func (w *XRPLSweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	lease, err := w.executions.ClaimPreparation(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoPreparation) || errors.Is(err, ErrDependentTopUpDeferred) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil || !validPreparationLease(*lease) {
		return ErrExecutionConflict
	}
	if lease.Namespace != XRPLProfile.Namespace {
		// The claim is scoped to this worker's networks, so reaching here means a
		// blockchain changed family underneath a running deployment. Refusing is
		// the only safe answer: the lease is real and now leased to us, and signing
		// it with an XRPL key would spend on whatever chain it moved to.
		return fmt.Errorf(
			"%w: the XRPL sweep worker claimed a %s lease",
			ErrPolicyDrift, lease.Namespace,
		)
	}

	prepared, err := w.executions.PrepareXRPLSignedAttempt(ctx, *lease, w.planning)
	if err != nil {
		return err
	}
	if prepared == nil {
		return ErrExecutionConflict
	}

	// The broadcast runs on a context detached from cancellation. Once bytes may
	// have reached a node, the outcome must be recorded even if the process is
	// shutting down -- an unrecorded send is exactly the ambiguity this lane
	// exists to avoid.
	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx), w.leaseDuration,
	)
	defer cancelBroadcast()
	return w.executions.BroadcastInitial(
		broadcastContext, *prepared, w.leaseDuration, w.broadcastTimeout,
		func(sendContext context.Context, wire []byte) (string, error) {
			return w.broadcastXRPLSweep(sendContext, wire, prepared.TxHash)
		},
	)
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

// SettleNext links one broadcast consolidation to its canonical transaction and
// closes the leg once ingestion has posted the exact fee. It makes no node
// request.
//
// The sender it settles against is the SOURCE, unlike Solana. On XRPL the
// account that signs is the account that pays, so canonical ingestion records
// the deposit account as sender_address and sweepSettlementSenderMatches --
// which branches on the profile's FeePayerIsSeparate -- compares exactly that.
func (w *XRPLSweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	_, err := w.executions.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	return err
}

// RecoverExpired routes one crashed-after-prepare attempt into reconciliation.
// It makes no node request and leaves the signed bytes untouched -- the replay
// path re-derives the transaction id from them instead, which is what makes the
// recovery exact.
func (w *XRPLSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidXRPLSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}
