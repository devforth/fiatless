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

// chainLane is what genuinely varies per chain family in the sweep lifecycle:
// which balance a candidate is observed and reserved against, which signed
// bytes get prepared, how they reach the network, and the chain's own
// namespace and sweepable standards.
//
// Everything else -- claiming a planning session, picking a candidate,
// claiming and broadcasting a preparation, settling and recovering -- is one
// chainSweepWorker shared by every account-model chain. EVM keeps its own
// SweepWorker rather than implementing this interface: it also carries
// reconciliation, reorg escalation and unpreparable-terminalisation, which have
// no counterpart on any of the chains below.
type chainLane interface {
	// Namespace is this lane's chain_runtime_identities.namespace, e.g.
	// TronProfile.Namespace. newChainSweepWorker checks it against the profile
	// it was given so a lane can never drive a worker labelled for another
	// chain.
	Namespace() string
	// Standards are the asset standards this lane enrols into sweep sessions.
	Standards() []models.AssetStandard
	// reserve observes and plans one candidate, holding its fee. It is the
	// whole per-chain body of what used to be each chain's own ReserveNext:
	// Tron and Solana share a native/token dispatch through their own
	// observeForStandard, and XRPL inlines its own observation because its
	// plan needs the account reserve alongside the balance -- see
	// XRPLSweepWorker.reserve.
	reserve(ctx context.Context, candidate sweepReservationCandidate) error
	// prepare signs one claimed leg. Its underlying network argument is
	// chain-typed (TronPlanningNetwork, SolanaPlanningNetwork,
	// XRPLPlanningNetwork), which is the one reason ProcessNext cannot call
	// Prepare*SignedAttempt directly and must go through the lane instead.
	prepare(ctx context.Context, lease PreparationLease) (*PreparedSweepAttempt, error)
	// broadcast sends the exact persisted bytes and returns the hash to settle
	// against, which is always this lane's OWN hash, never the network's raw
	// reply -- see broadcastTronSweep for why.
	broadcast(ctx context.Context, wire []byte, expectedHash string) (string, error)
	// provesExpiryUnsent reports whether protect_evm_sweep_leg_execution
	// (migration 8) can prove a no-send for this family. The trigger reads
	// tron_sweep_transaction_intents by name and compares its expiration to
	// the clock, so today only Tron can reach `expired_unsent`; Solana's
	// blockhash horizon and XRPL's last ledger are recorded in their own
	// sidecars but no frozen migration reads them. sweepTasks schedules the
	// expiry loop only where this is true, because a loop the trigger always
	// refuses would park every candidate as expiry_proof_refused -- a terminal,
	// immutable status -- and turn a recoverable wedge into a permanent one.
	provesExpiryUnsent() bool
}

// ErrExpiryProofUnavailable reports a lane whose family has no schema-backed
// no-send proof, so nothing can release its wedged fee holds yet.
var ErrExpiryProofUnavailable = errors.New(
	"the schema cannot yet prove a no-send for this sweep family",
)

// WorkerConfig bounds one chainSweepWorker. Every per-chain
// {Tron,Solana,XRPL}SweepWorkerConfig projects onto this one at construction,
// the same way SweepTaskConfig projects onto SweepWorkerConfig for EVM.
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
// XRPLSweepWorker each embed one, supplying the per-chain operations above and
// any exit unique to their own chain, such as Tron's TerminaliseExpired.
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

// newChainSweepWorker builds the shared half of a chain sweep worker.
//
// It takes store and executions directly, rather than reading them off lane,
// because PlanNext, SettleNext, RecoverExpired and QueueSessions read and
// write through them without ever going through the lane -- they are not
// chain-specific, so there is nothing for the lane to decide.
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
	// Each per-chain constructor validates its own network's shape before this
	// point. This is the belt-and-suspenders check for newChainSweepWorker
	// itself: a lane built for one chain must never drive a worker labelled for
	// another, or it would sign against the wrong chain's reserve.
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

// QueueSessions closes every finished sweep session on this lane's networks
// and then opens one per project/asset holding sweepable balances. It is a
// no-op for a project/asset that already has an open one.
//
// # Why the completion call is not optional
//
// sweepSessionCandidates requires `completed_at IS NULL`, and migration 61's
// uq_evm_sweep_sessions_active_asset admits one open session per (project,
// blockchain, asset). A lane that never wrote completed_at would enrol the
// wallets that existed at the first tick -- planning_cutoff_at is frozen at
// creation -- and every later deposit would be invisible to sweeping forever.
// That is exactly how the Tron lane originally shipped, and it looked FIXED:
// the shared selector carried the right predicate and had no writer, so a
// reader checking whether the lane repeats found the right SQL and the wrong
// lane.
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

// reservationToken derives the idempotency key of one item's reservation.
//
// ReservePlanRequest.ReservationToken is what makes a reservation replayable. A
// random one per attempt would make two workers racing the same item produce
// two DIFFERENT commands, and the second would be refused as a conflict after
// its node calls had already been spent. Deriving it from the item makes the
// race converge: both workers issue the same command, and the loser replays
// the winner's reservation.
//
// The salt must never change for a family: a different salt for the same item
// is a different command, so an in-flight reservation would stop replaying and
// be refused as a conflict for as long as the item lives. The three salts in
// use are pinned by TestSweepReservationTokensAreDerivedFromTheItemAndFamily.
func (w *chainSweepWorker) reservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, w.lane.Namespace()+"-sweep-reservation:1")
}

// ReserveNext takes one queued item through balance observation, planning and
// the fee hold.
//
// The three steps are one tick rather than three tasks because they are one
// freshness window: the observation, the fee quote and the hold are all
// checked against a maximum age at commit, and spreading them across
// separately scheduled tasks would let an item sit between them until its own
// evidence expired. What "observation" and "the hold" mean is genuinely per
// chain -- XRPL's plan needs the account reserve alongside the balance -- so
// this method only picks the candidate; chainLane.reserve does the rest.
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
		// The plan said do not sweep -- a zero balance, or a balance below the
		// threshold once the fee is subtracted. The item is already durably
		// skipped by the planning write, so this is progress, not a failure.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier sweep holds this address. Backing off is
		// the entire point of the lane mutex; the next tick picks another item.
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
		// The claim is scoped to this worker's networks, so reaching here means
		// a blockchain changed family underneath a running deployment. Refusing
		// is the only safe answer: the lease is real and now leased to us, and
		// signing it with the wrong chain's key would spend on whatever chain
		// it moved to.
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

	// The broadcast runs on a context detached from cancellation. Once bytes
	// may have reached a node, the outcome must be recorded even if the
	// process is shutting down -- an unrecorded send is exactly the ambiguity
	// this lane exists to avoid.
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
// without inclusion. It is the account-model chains' reconciliation, and the
// task that returns a wedged fee hold to the project -- on the one family
// whose proof the schema can read. Every other family gets
// ErrExpiryProofUnavailable rather than a silent no-op, so a caller can never
// mistake "nothing to release" for "nothing can be released".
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
// It makes no node request and leaves the signed bytes untouched -- each
// chain's replay path re-verifies them from scratch, which is what makes the
// recovery exact.
func (w *chainSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}

// ErrTronSweepBroadcastRefused reports a node that definitively refused the
// bytes. It is deliberately an ERROR rather than a rejection: see
// broadcastTronSweep for why a Tron refusal is not proof of a non-send.
var ErrTronSweepBroadcastRefused = errors.New("Tron node refused the sweep broadcast")

// TronSweepBroadcaster is the one capability TronSweepRPC deliberately lacks.
//
// Splitting it out is not ceremony. TronSweepNode is the observation and
// planning view, and it is used by code paths that must never be able to move
// money -- a fee quote, a balance read. Keeping send on a separate interface
// means those paths cannot broadcast even by mistake, and the type system says
// so rather than a comment. SolanaSweepBroadcaster and XRPLSweepBroadcaster
// exist for the identical reason, stated once here rather than three times:
// each chain's own RPC accepts and returns a genuinely different shape
// (BroadcastRaw takes raw bytes and reports a bool; Solana's Send and XRPL's
// Submit each take a differently-encoded string and report their own outcome
// enum), so the three interfaces cannot become one without reshaping the
// outbound client packages themselves.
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
// It embeds chainSweepWorker for everything durable and shared -- claiming
// preparation, broadcasting, settling, recovering -- and supplies the three
// genuinely Tron-shaped operations itself: which balance a candidate reserves
// against, how a claimed leg is signed, and how signed bytes reach a node. The
// one lane-shaped difference from EVM is reconciliation: SweepWorker resolves
// an ambiguous send by asking the node about the hash and comparing pending
// nonces, while Tron's expiration is inside the signed bytes, so once it
// passes, non-inclusion is a proof rather than an inference and
// TerminaliseExpired settles the case without a single node call.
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
	// Both network views must name the same blockchain. They are separate
	// values so each can be constructed where its own evidence lives, but a
	// worker that observed one network and planned against another would quote
	// a fee on the wrong chain's prices.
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

// broadcastTronSweep sends the exact persisted bytes.
//
// A definite node refusal is returned as an ERROR, which BroadcastInitial
// records as ambiguous rather than rejected. That looks over-cautious and is
// not: Tron's refusal codes include DUP_TRANSACTION_ERROR, which means the
// transaction was ALREADY accepted. Treating a refusal as proof of a non-send
// would release the fee hold and re-plan the address while the first transfer
// was confirming. Ambiguity here is resolved by the expiration, which is the
// one piece of evidence that cannot lie.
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

// provesExpiryUnsent is true for Tron alone: the expiration is inside the
// signed bytes and migration 8's trigger reads it.
func (w *TronSweepWorker) provesExpiryUnsent() bool { return true }

// observeForStandard reads the balances this item's plan will be built from
// and returns the observation's id.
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
