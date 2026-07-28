package evmsweep

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

var (
	ErrInvalidSolanaSweepWorker = errors.New("invalid Solana sweep worker configuration")
	// ErrSolanaSweepBroadcastRefused reports a cluster that did not accept the
	// bytes. It is deliberately an ERROR rather than a rejection: see
	// broadcastSolanaSweep for why a Solana refusal is not proof of a non-send.
	ErrSolanaSweepBroadcastRefused = errors.New("Solana cluster refused the sweep broadcast")
)

// SolanaSweepBroadcaster is the one capability SolanaSweepRPC deliberately
// lacks.
//
// Splitting it out is not ceremony. SolanaSweepRPC is the observation and
// planning view, used by paths that must never be able to move money — a fee
// quote, a balance read. Keeping send on a separate interface means those paths
// cannot broadcast even by mistake, and the type system says so rather than a
// comment. *solanaoutbound.NodeRPC satisfies both, which is fine: the SPLIT is
// at the call site, not at the implementation.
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
// lane.
//
// It is a sibling of SweepWorker and TronSweepWorker rather than a reuse of
// either, for one structural reason: SweepWorkerNode is stated in go-ethereum
// types — common.Address, types.Header, a nonce — and there is no Solana value
// to put in any of them. What all three SHARE is everything durable: they call
// ClaimPreparation, BroadcastInitial, SettleNextCanonicalSweep and
// RecoverExpiredInitialBroadcastForNetworks, which are the paths that touch
// money and are therefore the paths that must not be duplicated.
type SolanaSweepWorker struct {
	store       *Store
	executions  *ExecutionStore
	observation SolanaObservationNetwork
	planning    SolanaPlanningNetwork
	broadcaster SolanaSweepBroadcaster

	blockchainID     uuid.UUID
	networkIDs       []uuid.UUID
	owner            string
	leaseDuration    time.Duration
	planningPageSize time.Duration
	pageSize         int
	nodeTimeout      time.Duration
	broadcastTimeout time.Duration
}

func NewSolanaSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation SolanaObservationNetwork,
	planning SolanaPlanningNetwork,
	broadcaster SolanaSweepBroadcaster,
	config SolanaSweepWorkerConfig,
) (*SolanaSweepWorker, error) {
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
		return nil, ErrInvalidSolanaSweepWorker
	}
	// Both network views must name the same cluster. They are separate values so
	// each can be constructed where its own evidence lives, but a worker that
	// observed one cluster and planned against another would quote a fee for a
	// chain the transaction is never broadcast to.
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidSolanaSweepWorker
	}
	if !validSolanaReservationNetwork(planning) {
		return nil, ErrInvalidSolanaSweepWorker
	}
	if nilInterface(executions.solanaResolver) {
		// The store decides which family it can sign for, and a store built for
		// another one would take leases here and refuse every signature — a lane
		// that runs its whole schedule and consolidates nothing.
		return nil, ErrInvalidSolanaSweepWorker
	}
	return &SolanaSweepWorker{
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

func (w SolanaSweepWorker) String() string { return "<Solana sweep worker>" }

func (w SolanaSweepWorker) GoString() string { return w.String() }

// solanaSweepStandards are the two asset standards this lane can consolidate.
//
// Token-2022 is deliberately absent. Its transfer hooks and transfer fee mean
// the amount that ARRIVES is not the amount sent, and a consolidation plan is
// built from the amount it expects to move — so it is refused by name in
// sweepableStandards rather than swept on an assumption.
var solanaSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardSolanaSPL,
}

// QueueSolanaSweepSessions closes every finished Solana session and then opens
// one per project/asset holding consolidatable balances on this cluster.
//
// The completion call is not optional. sweepSessionCandidates requires
// `completed_at IS NULL` and migration 61 admits one open session per
// (project, blockchain, asset), so a lane that never wrote completed_at would
// enrol the wallets that existed at the first tick — planning_cutoff_at is
// frozen at creation — and every later deposit would be invisible to
// consolidation forever. That is exactly how the Tron lane shipped, and it
// looked FIXED, because the shared selector carried the right predicate and had
// no writer.
func (w *SolanaSweepWorker) QueueSolanaSweepSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
	}
	if _, err := w.store.CompleteFinishedSessions(ctx, w.networkIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, w.store.db, w.networkIDs, solanaSweepStandards,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, w.store, w.owner, candidates)
}

// PlanNext advances one planning session by one page. It makes no node request:
// enrolment reads deposit wallets, and every balance and fee read happens later,
// per item, under that item's own freshness window.
func (w *SolanaSweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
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
func (w *SolanaSweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
	}
	candidate, found, err := nextReservableSweepItem(
		ctx, w.store.db, w.networkIDs, SolanaProfile.Namespace,
		solanaSweepStandards, w.nodeTimeout,
	)
	if err != nil || !found {
		return err
	}

	// The asset standard decides the whole path: which balance is read and which
	// planner prices it. It comes from the session's chain asset rather than
	// being inferred, because a SOL and an SPL consolidation of the same address
	// are otherwise indistinguishable here.
	observationID, err := w.observeForStandard(ctx, candidate)
	if err != nil {
		return err
	}

	planningContext, cancelPlanning := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancelPlanning()
	request := ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observationID,
		ReservationToken: solanaSweepReservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}
	if candidate.Standard == models.AssetStandardNative {
		_, _, err = w.store.ReserveLatestSolanaNativePlan(
			planningContext, request, w.planning,
		)
	} else {
		_, _, err = w.store.ReserveLatestSolanaSPLPlan(
			planningContext, request, w.planning,
		)
	}
	if errors.Is(err, ErrNoReservablePlan) {
		// The plan said do not consolidate — a zero balance, or one below the
		// threshold. The item is already durably skipped by the planning write, so
		// this is progress, not a failure.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier consolidation holds this address. Backing off
		// is the entire point of the lane mutex; the next tick picks another item.
		return nil
	}
	return err
}

// ProcessNext signs and broadcasts one reserved Solana consolidation.
func (w *SolanaSweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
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
	if lease.Namespace != SolanaProfile.Namespace {
		// The claim is scoped to this worker's networks, so reaching here means a
		// blockchain changed family underneath a running deployment. Refusing is
		// the only safe answer: the lease is real and now leased to us, and
		// signing it with a Solana key would spend on whatever chain it moved to.
		return fmt.Errorf(
			"%w: the Solana sweep worker claimed a %s lease",
			ErrPolicyDrift, lease.Namespace,
		)
	}

	prepared, err := w.executions.PrepareSolanaSignedAttempt(ctx, *lease, w.planning)
	if err != nil {
		return err
	}
	if prepared == nil {
		return ErrExecutionConflict
	}

	// The broadcast runs on a context detached from cancellation. Once bytes may
	// have reached a node, the outcome must be recorded even if the process is
	// shutting down — an unrecorded send is exactly the ambiguity this lane
	// exists to avoid.
	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx), w.leaseDuration,
	)
	defer cancelBroadcast()
	return w.executions.BroadcastInitial(
		broadcastContext, *prepared, w.leaseDuration, w.broadcastTimeout,
		func(sendContext context.Context, wire []byte) (string, error) {
			return w.broadcastSolanaSweep(sendContext, wire, prepared.TxHash)
		},
	)
}

// broadcastSolanaSweep sends the exact persisted bytes.
//
// # Why anything but an accepted send is an ERROR
//
// BroadcastInitial records a returned error as AMBIGUOUS rather than rejected,
// and on this chain that is the honest classification for everything except a
// clean accept. A Solana preflight failure and a lost connection are
// indistinguishable from outside, and one of the shapes the cluster returns —
// "already processed" — means the transaction is ALREADY IN THE LEDGER. Treating
// a refusal as proof of a non-send would release the fee hold and re-plan the
// address while the first transfer was confirming. NodeRPC.Send already folds
// "already processed" into accepted for that exact reason.
//
// The reference returned is the hash from OUR OWN BYTES, never the node's echo
// converted blindly: the cluster answers in base58 and this deployment stores
// one spelling, 0x-hex. The node's answer is still used — it is compared, and a
// disagreement is a refusal, because a node that accepted different bytes than
// the ones we hold is a node whose answer we cannot settle against.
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
	// An empty signature is the "already processed" arm: the cluster has the
	// transaction and did not re-report its id. Our own hash is the right answer
	// there, and it is the same hash the ledger carries.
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

// SettleNext links one broadcast consolidation to its canonical transaction and
// closes the leg once ingestion has posted the exact fee. It makes no node
// request.
//
// The sender it settles against is the FEE PAYER, not the source: canonical
// ingestion records message account zero as sender_address because a Solana
// transaction names no sender, and on a consolidation account zero is the
// treasury. sweepSettlementSenderMatches already branches on that, keyed on the
// profile's FeePayerIsSeparate — without it every Solana consolidation would
// fail settlement as an ordinary conflict, the hold would stay active, and the
// lane would report no work rather than an error.
func (w *SolanaSweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
	}
	_, err := w.executions.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	return err
}

// RecoverExpired routes one crashed-after-prepare attempt into reconciliation.
// It makes no node request and leaves the signed bytes untouched — the replay
// path re-verifies them instead, which is what makes the recovery exact.
func (w *SolanaSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSolanaSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}

// observeForStandard reads the balances this item's plan will be built from and
// returns the observation's id.
//
// Native and SPL write to different tables — evm_sweep_balance_observations and
// evm_sweep_erc20_balance_observations — so there is no shared return type to
// hand back, only the id the planner needs.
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
		// The selector already filters to these two, so reaching here means an
		// asset changed standard under a running session — Token-2022 being the
		// one that matters, since it is deliberately not consolidatable. Refusing
		// is the only safe answer: every downstream path assumes one of the two.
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

// solanaSweepReservationToken derives the idempotency key from the item, so two
// workers racing one item issue the SAME command and the loser replays the
// winner's reservation instead of being refused after spending its node calls.
func solanaSweepReservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, "solana-sweep-reservation:1")
}
