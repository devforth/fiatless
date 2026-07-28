package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var (
	ErrInvalidTronSweepWorker = errors.New("invalid Tron sweep worker configuration")
	// ErrTronSweepBroadcastRefused reports a node that definitively refused the
	// bytes. It is deliberately an ERROR rather than a rejection: see
	// broadcastTronSweep for why a Tron refusal is not proof of a non-send.
	ErrTronSweepBroadcastRefused = errors.New("Tron node refused the sweep broadcast")
)

// TronSweepBroadcaster is the one capability TronSweepRPC deliberately lacks.
//
// Splitting it out is not ceremony. TronSweepNode is the observation and
// planning view, and it is used by code paths that must never be able to move
// money -- a fee quote, a balance read. Keeping send on a separate interface
// means those paths cannot broadcast even by mistake, and the type system says
// so rather than a comment.
type TronSweepBroadcaster interface {
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
}

type TronSweepWorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

// TronSweepWorker drives one Tron network through the whole sweep lane.
//
// It is a sibling of SweepWorker rather than a reuse of it, for one structural
// reason: SweepWorkerNode is stated in go-ethereum types -- common.Address,
// types.Header, a nonce -- and there is no Tron value to put in any of them.
// What the two DO share is everything durable: both call ClaimPreparation,
// BroadcastInitial, SettleNextCanonicalSweep and
// RecoverExpiredInitialBroadcastForNetworks, which are the paths that touch
// money and are therefore the paths that must not be duplicated.
//
// The one lane-shaped difference is reconciliation. SweepWorker resolves an
// ambiguous EVM send by asking the node about the hash and comparing pending
// nonces. Tron needs none of that: the expiration is inside the signed bytes, so
// once it passes, non-inclusion is a proof rather than an inference, and
// TerminaliseExpiredUnsent settles the case without a single node call.
type TronSweepWorker struct {
	store       *Store
	executions  *ExecutionStore
	observation TronObservationNetwork
	planning    TronPlanningNetwork
	broadcaster TronSweepBroadcaster

	blockchainID     uuid.UUID
	networkIDs       []uuid.UUID
	owner            string
	leaseDuration    time.Duration
	planningPageSize int
	nodeTimeout      time.Duration
	broadcastTimeout time.Duration
}

func NewTronSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation TronObservationNetwork,
	planning TronPlanningNetwork,
	broadcaster TronSweepBroadcaster,
	config TronSweepWorkerConfig,
) (*TronSweepWorker, error) {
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
		return nil, ErrInvalidTronSweepWorker
	}
	// All three network views must name the same blockchain. They are separate
	// values so each can be constructed where its own evidence lives, but a
	// worker that observed one network and planned against another would quote a
	// fee on the wrong chain's prices.
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidTronSweepWorker
	}
	if !validTronReservationNetwork(planning) {
		return nil, ErrInvalidTronSweepWorker
	}
	return &TronSweepWorker{
		store: store, executions: executions,
		observation: observation, planning: planning, broadcaster: broadcaster,
		blockchainID:     observation.blockchainID,
		networkIDs:       []uuid.UUID{observation.blockchainID},
		owner:            config.Owner,
		leaseDuration:    config.LeaseDuration,
		planningPageSize: config.PlanningPageSize,
		nodeTimeout:      config.NodeTimeout,
		broadcastTimeout: config.BroadcastTimeout,
	}, nil
}

func (w TronSweepWorker) String() string { return "<Tron sweep worker>" }

func (w TronSweepWorker) GoString() string { return w.String() }

// PlanNext advances one planning session by one page. It makes no node request:
// enrolment reads deposit wallets, and every balance and fee read happens later,
// per item, under that item's own freshness window.
func (w *TronSweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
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
	_, err = w.store.AdvancePlanningPage(ctx, *lease, w.planningPageSize)
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrPolicyDrift) {
		// Both are ordinary outcomes of a contended or drifting lane, and both
		// already recorded their own durable consequence. Returning them would
		// make a healthy lane log errors on every tick.
		return nil
	}
	return err
}

// ReserveNext takes one queued item through balance observation, planning and
// the fee hold.
//
// The three steps are one tick rather than three tasks because they are one
// freshness window: the observation, the fee quote and the hold are all checked
// against a maximum age at commit, and spreading them across separately
// scheduled tasks would let an item sit between them until its own evidence
// expired.
func (w *TronSweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
	}
	candidate, found, err := w.nextReservableItem(ctx)
	if err != nil || !found {
		return err
	}

	// The asset standard decides the whole path: which balance is read, which
	// planner prices it, and whether the plan has one leg or two. It comes from
	// the session's chain asset rather than being inferred, because a native and
	// a token sweep of the same address are otherwise indistinguishable here.
	observationID, err := w.observeForStandard(ctx, candidate)
	if err != nil {
		return err
	}

	planningContext, cancelPlanning := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancelPlanning()
	request := ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observationID,
		ReservationToken: tronSweepReservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}
	if candidate.Standard == models.AssetStandardNative {
		_, _, err = w.store.ReserveLatestTronNativePlan(
			planningContext, request, w.planning,
		)
	} else {
		_, _, err = w.store.ReserveLatestTronTRC20Plan(
			planningContext, request, w.planning,
		)
	}
	if errors.Is(err, ErrNoReservablePlan) {
		// The plan said do not sweep -- a zero balance, or a balance below the
		// threshold once the fee is subtracted. The item is already durably
		// skipped by the planning write, so this is progress, not a failure.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier sweep holds this address. Backing off is the
		// entire point of the lane mutex; the next tick picks another item.
		return nil
	}
	return err
}

// ProcessNext signs and broadcasts one reserved Tron sweep.
func (w *TronSweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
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
	if lease.Namespace != TronProfile.Namespace {
		// The claim is scoped to this worker's networks, so reaching here means
		// a blockchain changed family underneath a running deployment. Refusing
		// is the only safe answer: the lease is real and now leased to us, and
		// signing it with a Tron key would spend on whatever chain it moved to.
		return fmt.Errorf(
			"%w: the Tron sweep worker claimed a %s lease",
			ErrPolicyDrift, lease.Namespace,
		)
	}

	prepared, err := w.executions.PrepareTronSignedAttempt(ctx, *lease, w.planning)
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
			return w.broadcastTronSweep(sendContext, wire, prepared.TxHash)
		},
	)
}

// broadcastTronSweep sends the exact persisted bytes.
//
// A definite node refusal is returned as an ERROR, which BroadcastInitial
// records as ambiguous rather than rejected. That looks over-cautious and is
// not: Tron's refusal codes include DUP_TRANSACTION_ERROR, which means the
// transaction was ALREADY accepted. Treating a refusal as proof of a non-send
// would release the fee hold and re-plan the address while the first transfer
// was confirming. Ambiguity here is resolved by the expiration, which is the one
// piece of evidence that cannot lie.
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
	// Tron's broadcast reply carries a result code, not a hash. The transaction
	// id is the hash of the body we signed, so the value BroadcastInitial
	// compares against the intent comes from our own bytes -- which is what it
	// was already comparing on EVM, just via the node's echo.
	return expectedHash, nil
}

// SettleNext links one broadcast sweep to its canonical transaction and closes
// the leg once ingestion has posted the exact fee. It makes no node request.
func (w *TronSweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
	}
	_, err := w.executions.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	return err
}

// RecoverExpired routes one crashed-after-prepare attempt into reconciliation.
// It makes no node request and leaves the signed bytes untouched.
func (w *TronSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}

// TerminaliseExpired releases one sweep whose signed bytes provably expired
// without inclusion. This is Tron's reconciliation, and it is the task that
// returns a wedged fee hold to the project.
func (w *TronSweepWorker) TerminaliseExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
	}
	_, err := w.executions.TerminaliseExpiredUnsent(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoExpiredUnsentExecution) {
		return nil
	}
	return err
}

// observeForStandard reads the balances this item's plan will be built from and
// returns the observation's id.
//
// Native and TRC-20 write to different tables -- evm_sweep_balance_observations
// and evm_sweep_erc20_balance_observations -- so there is no shared return type
// to hand back, only the id the planner needs.
func (w *TronSweepWorker) observeForStandard(
	ctx context.Context,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	observationContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancel()

	if candidate.Standard == models.AssetStandardNative {
		observation, _, err := w.store.ObserveTronNativeBalance(
			observationContext, candidate.ItemID, w.observation,
		)
		if err != nil {
			return uuid.Nil, err
		}
		if observation.ID == uuid.Nil {
			return uuid.Nil, ErrTronObservationNode
		}
		return observation.ID, nil
	}
	if candidate.Standard != models.AssetStandardTronTRC20 {
		// The selector already filters to these two, so reaching here means an
		// asset changed standard under a running session. Refusing is the only
		// safe answer: every downstream path assumes one of the two shapes.
		return uuid.Nil, fmt.Errorf(
			"%w: a Tron sweep item carries the unsupported standard %q",
			ErrPolicyDrift, candidate.Standard,
		)
	}
	observation, _, err := w.store.ObserveTronTRC20Balances(
		observationContext, candidate.ItemID, w.observation,
	)
	if err != nil {
		return uuid.Nil, err
	}
	if observation.ID == uuid.Nil {
		return uuid.Nil, ErrTronTRC20ObservationNode
	}
	return observation.ID, nil
}

// tronSweepStandards are the two asset standards the Tron lane can sweep.
var tronSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardTronTRC20,
}

// nextReservableItem picks one enrolled Tron item that has no fee hold yet. See
// nextReservableSweepItem for why the pick is windowed and random.
func (w *TronSweepWorker) nextReservableItem(
	ctx context.Context,
) (sweepReservationCandidate, bool, error) {
	return nextReservableSweepItem(
		ctx, w.store.db, w.networkIDs, TronProfile.Namespace, tronSweepStandards,
		w.nodeTimeout,
	)
}

// tronSweepReservationToken derives the idempotency key from the item.
//
// ReservePlanRequest.ReservationToken is what makes a reservation replayable. A
// random one per attempt would make two workers racing the same item produce two
// DIFFERENT commands, and the second would be refused as a conflict after its
// node calls had already been spent. Deriving it from the item makes the race
// converge instead: both workers issue the same command, and the loser replays
// the winner's reservation.
func tronSweepReservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, "tron-sweep-reservation:1")
}

// QueueTronSweepSessions closes every finished Tron sweep session and then opens
// one per project/asset holding sweepable balances on this network. It is a
// no-op for a project/asset that already has an open one.
//
// # Why the completion call is here and not optional
//
// sweepSessionCandidates requires `completed_at IS NULL`, and migration 61's
// uq_evm_sweep_sessions_active_asset admits one open session per
// (project, blockchain, asset). Nothing on the Tron path ever wrote completed_at
// — CompleteFinishedSessions had exactly one caller, QueueDueEVMSessions — so
// Tron kept the pre-migration-61 behaviour: the first tick enrolled the wallets
// that existed at that instant (planning_cutoff_at is frozen at creation) and
// every wallet and every later deposit was invisible to sweeping forever.
//
// Silently, and worse than silently: the lane looked FIXED. The shared selector
// had grown the completed_at predicate, so a reader checking whether Tron
// repeats found the right SQL and the wrong lane.
func (w *TronSweepWorker) QueueTronSweepSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidTronSweepWorker
	}
	if _, err := w.store.CompleteFinishedSessions(ctx, w.networkIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, w.store.db, w.networkIDs, tronSweepStandards,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, w.store, w.owner, candidates)
}
