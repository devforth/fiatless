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

// chainLane is what varies per chain family in the sweep lifecycle: which
// balance a candidate is observed and reserved against, which signed bytes get
// prepared, how they reach the network, and the family's namespace and
// sweepable standards. Everything else is one chainSweepWorker shared by every
// account-model chain. EVM keeps its own SweepWorker: it also carries
// reconciliation, reorg escalation and unpreparable-terminalisation.
type chainLane interface {
	// Namespace is this lane's chain_runtime_identities.namespace;
	// newChainSweepWorker checks it against the profile it was given.
	Namespace() string
	// Standards are the asset standards this lane enrols into sweep sessions.
	Standards() []models.AssetStandard
	// reserve observes and plans one candidate, holding its fee. Tron and
	// Solana dispatch on standard through observeForStandard; XRPL inlines its
	// observation because its plan needs the account reserve too.
	reserve(ctx context.Context, candidate sweepReservationCandidate) error
	// prepare signs one claimed leg; its network argument is chain-typed, which
	// is why ProcessNext cannot call Prepare*SignedAttempt directly.
	prepare(ctx context.Context, lease PreparationLease) (*PreparedSweepAttempt, error)
	// broadcast sends the exact persisted bytes and returns the hash to settle
	// against: always this lane's own hash, never the network's raw reply.
	broadcast(ctx context.Context, wire []byte, expectedHash string) (string, error)
	// provesExpiryUnsent reports whether protect_evm_sweep_leg_execution can
	// prove a no-send for this family. The trigger reads
	// tron_sweep_transaction_intents by name and compares its expiration to the
	// clock, so only Tron reaches expired_unsent; Solana's blockhash horizon and
	// XRPL's last ledger sit in their own sidecars, unread. sweepTasks schedules
	// the expiry loop only where this is true: a loop the trigger always refuses
	// would park every candidate as expiry_proof_refused, permanently.
	provesExpiryUnsent() bool
}

// ErrExpiryProofUnavailable reports a lane whose family has no schema-backed
// no-send proof, so nothing can release its wedged fee holds yet.
var ErrExpiryProofUnavailable = errors.New(
	"the schema cannot yet prove a no-send for this sweep family",
)

// WorkerConfig bounds one chainSweepWorker; every per-chain
// {Tron,Solana,XRPL}SweepWorkerConfig projects onto it at construction.
type WorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

// chainSweepWorker drives one account-model chain through the whole sweep
// lane: session queueing, planning, reservation, signing and broadcast,
// settlement and crash recovery. TronSweepWorker, SolanaSweepWorker and
// XRPLSweepWorker each embed one and supply the chainLane operations.
type chainSweepWorker struct {
	store      *Store
	executions *ExecutionStore
	lane       chainLane

	blockchainID     uuid.UUID
	networkIDs       []uuid.UUID
	owner            string
	leaseDuration    time.Duration
	planningPageSize int
	nodeTimeout      time.Duration
	broadcastTimeout time.Duration
}

// newChainSweepWorker builds the shared half of a chain sweep worker. It takes
// store and executions directly because the chain-neutral loops never go
// through the lane.
func newChainSweepWorker(
	store *Store,
	executions *ExecutionStore,
	profile ProtocolProfile,
	blockchainID uuid.UUID,
	lane chainLane,
	cfg WorkerConfig,
) (*chainSweepWorker, error) {
	cfg.Owner = strings.TrimSpace(cfg.Owner)
	if store == nil || store.db == nil || executions == nil || executions.db == nil ||
		nilInterface(lane) || cfg.Owner == "" || len(cfg.Owner) > 255 ||
		cfg.LeaseDuration.Microseconds() <= 0 ||
		cfg.LeaseDuration > maxExecutionLeaseDuration ||
		cfg.LeaseDuration <= sweepWorkerPersistenceMargin ||
		cfg.PlanningPageSize <= 0 || cfg.PlanningPageSize > maxPlanningPageSize ||
		cfg.NodeTimeout.Microseconds() <= 0 ||
		cfg.BroadcastTimeout.Microseconds() <= 0 ||
		cfg.NodeTimeout >= cfg.LeaseDuration-sweepWorkerPersistenceMargin ||
		cfg.BroadcastTimeout >= cfg.LeaseDuration-sweepWorkerPersistenceMargin {
		return nil, ErrInvalidSweepWorker
	}
	// A lane built for one chain must never drive a worker labelled for another.
	if lane.Namespace() != profile.Namespace {
		return nil, ErrInvalidSweepWorker
	}
	return &chainSweepWorker{
		store: store, executions: executions, lane: lane,
		blockchainID: blockchainID, networkIDs: []uuid.UUID{blockchainID},
		owner: cfg.Owner, leaseDuration: cfg.LeaseDuration,
		planningPageSize: cfg.PlanningPageSize,
		nodeTimeout:      cfg.NodeTimeout, broadcastTimeout: cfg.BroadcastTimeout,
	}, nil
}

// QueueSessions closes every finished sweep session on this lane's networks and
// then opens one per project/asset holding sweepable balances; a no-op for a
// project/asset that already has an open one. The completion call is not
// optional: sweepSessionCandidates requires completed_at IS NULL and
// uq_evm_sweep_sessions_active_asset admits one open session per (project,
// blockchain, asset), so a lane that never completes sessions enrols only the
// wallets that existed at its first tick, forever.
func (w *chainSweepWorker) QueueSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	if _, err := w.store.CompleteFinishedSessions(ctx, w.networkIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, w.store.db, w.networkIDs, w.lane.Standards(),
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, w.store, w.owner, candidates)
}

// PlanNext advances one planning session by one page. It makes no node request:
// enrolment reads deposit wallets, and every balance and fee read happens later,
// per item, under that item's own freshness window.
func (w *chainSweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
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

// nextReservableItem picks one enrolled item on this lane that has no fee hold
// yet. See nextReservableSweepItem for why the pick is windowed and random.
func (w *chainSweepWorker) nextReservableItem(
	ctx context.Context,
) (sweepReservationCandidate, bool, error) {
	return nextReservableSweepItem(
		ctx, w.store.db, w.networkIDs, w.lane.Namespace(), w.lane.Standards(),
		w.nodeTimeout,
	)
}

// reservationToken derives the idempotency key of one item's reservation. A
// random token per attempt would make two workers racing one item issue two
// different commands, and the loser would be refused as a conflict after its
// node calls were spent; deriving it makes the loser replay the winner. The
// salt must never change for a family: a different salt is a different
// command, and an in-flight reservation would stop replaying.
func (w *chainSweepWorker) reservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, w.lane.Namespace()+"-sweep-reservation:1")
}

// ReserveNext takes one queued item through balance observation, planning and
// the fee hold in one tick, because the three share one freshness window;
// spreading them across tasks would let an item's evidence expire between
// them. Only the candidate pick is shared; chainLane.reserve does the rest.
func (w *chainSweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	candidate, found, err := w.nextReservableItem(ctx)
	if err != nil || !found {
		return err
	}
	err = w.lane.reserve(ctx, candidate)
	if errors.Is(err, ErrNoReservablePlan) {
		// The plan said do not sweep, and the item is already durably skipped.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier sweep holds this address; the next tick
		// picks another item.
		return nil
	}
	return err
}

// ProcessNext signs and broadcasts one reserved sweep.
func (w *chainSweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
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
	if lease.Namespace != w.lane.Namespace() {
		// A blockchain changed family under a running deployment; signing the
		// lease with the wrong chain's key would spend on whatever chain it
		// moved to.
		return fmt.Errorf(
			"%w: a %s sweep worker claimed a %s lease",
			ErrPolicyDrift, w.lane.Namespace(), lease.Namespace,
		)
	}

	prepared, err := w.lane.prepare(ctx, *lease)
	if err != nil {
		return err
	}
	if prepared == nil {
		return ErrExecutionConflict
	}

	// Detached from cancellation: once bytes may have reached a node, the
	// outcome must be recorded even during shutdown.
	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx), w.leaseDuration,
	)
	defer cancelBroadcast()
	return w.executions.BroadcastInitial(
		broadcastContext, *prepared, w.leaseDuration, w.broadcastTimeout,
		func(sendContext context.Context, wire []byte) (string, error) {
			return w.lane.broadcast(sendContext, wire, prepared.TxHash)
		},
	)
}

// SettleNext links one broadcast sweep to its canonical transaction and closes
// the leg once ingestion has posted the exact fee. It makes no node request.
func (w *chainSweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	_, err := w.executions.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	return err
}

// TerminaliseExpired releases one sweep whose signed bytes provably expired
// without inclusion, returning a wedged fee hold to the project. A family
// without a schema-readable proof gets ErrExpiryProofUnavailable rather than a
// silent no-op.
func (w *chainSweepWorker) TerminaliseExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	if !w.lane.provesExpiryUnsent() {
		return ErrExpiryProofUnavailable
	}
	_, err := w.executions.TerminaliseExpiredUnsent(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoExpiredUnsentExecution) {
		return nil
	}
	return err
}

// RecoverExpired routes one crashed-after-prepare attempt into reconciliation.
// It makes no node request and leaves the signed bytes untouched; the replay
// path re-verifies them from scratch.
func (w *chainSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}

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

type TronSweepWorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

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
	worker := &TronSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster,
	}
	inner, err := newChainSweepWorker(
		store, executions, TronProfile, observation.blockchainID, worker,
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
	return w.executions.PrepareTronSignedAttempt(ctx, lease, w.planning)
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

// provesExpiryUnsent is true for Tron alone: the expiration is inside the
// signed bytes and protect_evm_sweep_leg_execution reads it.
func (w *TronSweepWorker) provesExpiryUnsent() bool { return true }

// observeForStandard reads the balances this item's plan is built from and
// returns the observation id; native and TRC-20 observations live in different
// tables, so the id is the only shared return.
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
		// The selector filters to these two, so an asset changed standard under
		// a running session. Refusing is the only safe answer.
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
