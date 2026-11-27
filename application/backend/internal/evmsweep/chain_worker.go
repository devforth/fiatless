package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/sweeps"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

type chainLane interface {
	Namespace() string
	Standards() []models.AssetStandard
	reserve(ctx context.Context, candidate sweepReservationCandidate) error
	prepare(ctx context.Context, lease PreparationLease) (*PreparedSweepAttempt, error)
	// Returns this lane's own hash, never the network's raw reply.
	broadcast(ctx context.Context, wire []byte, expectedHash string) (string, error)
}

type WorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	// The most pages a planning claim takes; 0 pages on for half its lease or run.
	PlanningPagesPerClaim int
	NodeTimeout           time.Duration
	BroadcastTimeout      time.Duration
}

type chainSweepWorker struct {
	store      *Store
	executions *ExecutionStore
	lane       chainLane

	blockchainID     uuid.UUID
	networkIDs       []uuid.UUID
	owner            string
	leaseDuration    time.Duration
	planningPageSize int
	planningPages    int
	nodeTimeout      time.Duration
	broadcastTimeout time.Duration
}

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
		cfg.PlanningPageSize <= 0 || cfg.PlanningPageSize > maxPlanningPageSize || cfg.PlanningPagesPerClaim < 0 ||
		cfg.NodeTimeout.Microseconds() <= 0 ||
		cfg.BroadcastTimeout.Microseconds() <= 0 ||
		cfg.NodeTimeout >= cfg.LeaseDuration-sweepWorkerPersistenceMargin ||
		cfg.BroadcastTimeout >= cfg.LeaseDuration-sweepWorkerPersistenceMargin {
		return nil, ErrInvalidSweepWorker
	}
	if lane.Namespace() != profile.Namespace {
		return nil, ErrInvalidSweepWorker
	}
	return &chainSweepWorker{
		store: store, executions: executions, lane: lane,
		blockchainID: blockchainID, networkIDs: []uuid.UUID{blockchainID},
		owner: cfg.Owner, leaseDuration: cfg.LeaseDuration,
		planningPageSize: cfg.PlanningPageSize, planningPages: cfg.PlanningPagesPerClaim,
		nodeTimeout: cfg.NodeTimeout, broadcastTimeout: cfg.BroadcastTimeout,
	}, nil
}

func (w *chainSweepWorker) QueueSessions(ctx context.Context) error {
	return w.queueSessions(ctx, false)
}

// A person's Sweep now: the tick's own gates, past the network's auto sweep switch.
func (w *chainSweepWorker) QueueSessionsNow(ctx context.Context, networkID uuid.UUID) error {
	if w == nil || networkID != w.blockchainID {
		return ErrInvalidSweepWorker
	}
	return w.queueSessions(ctx, true)
}

// The lane's policies are read first; complete next: one open session per asset, so an uncompleted session blocks
// new wallets forever.
func (w *chainSweepWorker) queueSessions(ctx context.Context, manual bool) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	if err := sweeps.RefreshPolicies(ctx, w.store.policies); err != nil {
		return err
	}
	if _, err := w.store.CompleteFinishedSessions(ctx, w.networkIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, w.store.db, w.networkIDs, w.lane.Standards(), w.store.balanceSkipQuietPeriod, manual,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, w.store, w.owner, candidates)
}

func (w *chainSweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.store.ClaimPlanningForNetworks(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoPlanningSession) {
		if held, err := w.store.planningHeldByTheScanner(ctx, w.networkIDs); err != nil || !held {
			return err
		}
		err = ErrCheckpointUnavailable
	}
	if errors.Is(err, ErrPolicyUnavailable) {
		return nil
	}
	// The scanner's back-pressure claimed nothing, or the page refunded its claim: named, not failed.
	waits := func() {
		applog.L().Info("sweep planning waits for the scanner; the next tick plans",
			"namespace", w.lane.Namespace(), "network_ids", w.networkIDs)
	}
	if errors.Is(err, ErrCheckpointUnavailable) {
		waits()
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	err = w.store.advancePlanning(ctx, *lease, w.planningPageSize, w.planningPages, w.leaseDuration)
	if errors.Is(err, ErrCheckpointUnavailable) {
		waits()
		return nil
	}
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrPolicyDrift) {
		// Ordinary on a contended or drifting lane and already recorded durably; not worth an error log.
		return nil
	}
	return err
}

func (w *chainSweepWorker) nextReservableItem(
	ctx context.Context, waiting []uuid.UUID,
) (sweepReservationCandidate, bool, error) {
	return nextReservableSweepItem(
		ctx, w.store.db, w.networkIDs, w.lane.Namespace(), w.lane.Standards(),
		w.nodeTimeout, waiting,
	)
}

// Deterministic, so racing workers converge on one command; never change the salt.
func (w *chainSweepWorker) reservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, w.lane.Namespace()+"-sweep-reservation:1")
}

// Observe, plan and hold in one tick: the three share one freshness window.
func (w *chainSweepWorker) ReserveNext(ctx context.Context) error {
	return w.reserveNext(ctx, nil)
}

// The asset's sweeps wait, uncharged; the pass moves past it and the next asks it again.
var errAssetSitsThePassOut = errors.New("the asset's sweeps wait this pass")

// waiting: the assets this pass leaves out, uncharged (on Tron, every token its probe did not accept).
func (w *chainSweepWorker) reserveNext(ctx context.Context, waiting []uuid.UUID) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	ctx = sweeps.IdentifyOncePerBurst(ctx)
	candidate, found, err := w.nextReservableItem(ctx, waiting)
	if err == nil && !found {
		held, readErr := reservationHeldByTheScanner(ctx, w.store.db, w.networkIDs, w.lane.Namespace())
		nameScannerWait("sweep reservation waits for the scanner; the next tick reserves", w.lane.Namespace(), held,
			readErr)
	}
	if err != nil || !found {
		return err
	}
	err = w.lane.reserve(ctx, candidate)
	if errors.Is(err, errAssetSitsThePassOut) {
		// Left in the window, a held asset's items crowd out every other one.
		return w.reserveNext(ctx, append(waiting, candidate.ChainAssetID))
	}
	if err == nil || errors.Is(err, ErrNoReservablePlan) {
		// Reserved, or the plan said do not sweep and the item is already durably skipped.
		tasks.MarkMoved(ctx)
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) || errors.Is(err, ErrTreasuryHold) {
		// A withdrawal or an earlier sweep holds this address, or the token is held; the next tick picks another item.
		return nil
	}
	if errors.Is(err, ErrCheckpointUnavailable) {
		// The scanner's back-pressure, uncharged and named, not failed: a real stall shows in the scanner's own checks.
		applog.L().Info("sweep reservation waits for the scanner; the next tick reserves",
			"namespace", w.lane.Namespace(), "network_ids", w.networkIDs, "item_id", candidate.ItemID)
		return nil
	}
	if sweepBackPressure(ctx, err) {
		return err
	}
	// Charged, so an item that can never be reserved leaves its session instead of holding it open.
	return w.store.chargeSweepItemAttempt(ctx, candidate, err)
}

const backPressureRetryInterval = 250 * time.Millisecond

// Waits out the scanner's back-pressure until deadline: a claimed leg under its own lease, rather than let it lapse and
// spend another claim; an EVM reservation inside its tick.
func waitOutBackPressure(ctx context.Context, err error, deadline time.Time) bool {
	if !errors.Is(err, ErrCheckpointUnavailable) || time.Until(deadline) < backPressureRetryInterval {
		return false
	}
	timer := time.NewTimer(backPressureRetryInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Nothing about the item: a silent node, a stale scanner, the tick's deadline, or a project short of the fee.
func sweepBackPressure(ctx context.Context, err error) bool {
	var tron *TronSweepRPCError
	var solana *SolanaSweepRPCError
	var xrpl *XRPLSweepRPCError
	return ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrCheckpointUnavailable) || errors.Is(err, ErrPlanningEvidenceExpired) ||
		errors.Is(err, evmoutbound.ErrInsufficientBalance) ||
		errors.As(err, &tron) || errors.As(err, &solana) || errors.As(err, &xrpl)
}

func (w *chainSweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.executions.ClaimPreparation(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoPreparation) {
		held, readErr := w.executions.preparationHeldByTheScanner(ctx, w.networkIDs)
		nameScannerWait("sweep execution waits for the scanner; the next tick sends", w.lane.Namespace(), held, readErr)
	}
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
		// Signing with the wrong family's key would spend on whatever chain the blockchain moved to.
		return fmt.Errorf(
			"%w: a %s sweep worker claimed a %s lease",
			ErrPolicyDrift, w.lane.Namespace(), lease.Namespace,
		)
	}

	deadline := time.Now().Add(w.leaseDuration / 2)
	prepared, err := w.lane.prepare(ctx, *lease)
	for waitOutBackPressure(ctx, err, deadline) {
		prepared, err = w.lane.prepare(ctx, *lease)
	}
	if err != nil {
		err = missedClaim(ctx, w.executions.ReleaseUnsignedPlan, *lease, err)
		if waitsOutTheFee(err, *lease) {
			return nil
		}
		return err
	}
	if prepared == nil {
		return ErrExecutionConflict
	}

	// Detached from cancellation: once bytes may have reached a node, the outcome must be recorded.
	broadcastContext, cancelBroadcast := context.WithTimeout(
		context.WithoutCancel(ctx), w.leaseDuration,
	)
	defer cancelBroadcast()
	err = w.executions.BroadcastInitial(
		broadcastContext, *prepared, w.leaseDuration, w.broadcastTimeout,
		func(sendContext context.Context, wire []byte) (string, error) {
			return w.lane.broadcast(sendContext, wire, prepared.TxHash)
		},
	)
	if err == nil {
		tasks.MarkMoved(ctx)
	}
	return err
}

func (w *chainSweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	result, err := w.executions.SettleNextCanonicalSweep(ctx, w.owner, w.networkIDs)
	if errors.Is(err, ErrNoSweepSettlement) {
		return nil
	}
	if err == nil && result.Settled {
		tasks.MarkMoved(ctx)
	}
	return err
}

func (w *chainSweepWorker) TerminaliseExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	ended, err := w.executions.TerminaliseExpiredUnsent(ctx, w.owner, w.networkIDs)
	return stepped(ctx, ended, err, ErrNoExpiredUnsentExecution)
}

// Family-neutral: the leg never signed, so no chain proof is needed.
func (w *chainSweepWorker) ReleaseUnpreparableSweeps(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	parked, err := TerminaliseExhaustedPreparation(ctx, w.executions.db, w.owner, w.networkIDs)
	return stepped(ctx, parked, err, ErrNoExhaustedPreparation)
}

// The other exit from reconciliation_required: the ambiguous send landed.
func (w *chainSweepWorker) AdoptLanded(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	adopted, err := w.executions.AdoptLandedSweep(ctx, w.owner, w.leaseDuration, w.networkIDs)
	return stepped(ctx, adopted, err, ErrNoLandedSweep)
}

// A database-only exit's outcome: none is no work, and a leg it moved marks the run.
func stepped(ctx context.Context, moved uuid.UUID, err, none error) error {
	if errors.Is(err, none) {
		return nil
	}
	if err == nil && moved != uuid.Nil {
		tasks.MarkMoved(ctx)
	}
	return err
}

func (w *chainSweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.executions.RecoverExpiredInitialBroadcastForNetworks(
		ctx, w.owner, w.networkIDs,
	)
}
