package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/tasks"
	"fiatless/internal/treasurycustody"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const sweepReservationCandidateWindow = 50

type sweepSessionCandidate struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
}

type sweepReservationCandidate struct {
	ItemID          uuid.UUID            `gorm:"column:item_id"`
	BlockchainID    uuid.UUID            `gorm:"column:blockchain_id"`
	Standard        models.AssetStandard `gorm:"column:standard"`
	DepositWalletID uuid.UUID            `gorm:"column:deposit_wallet_id"`
	ChainAssetID    uuid.UUID            `gorm:"column:chain_asset_id"`
}

// One session plans at a time; one still draining past followAfter lets the next open, so a wallet with news does not
// wait for a long drain. Wallets must have finished history sync, or their confirmed balance is not trustworthy.
// Only a person's Sweep now (manual) opens one on a network whose auto sweep is off, or before its interval.
func sweepSessionCandidates(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	standards []models.AssetStandard,
	followAfter time.Duration,
	manual bool,
) ([]sweepSessionCandidate, error) {
	var candidates []sweepSessionCandidate
	result := db.WithContext(ctx).Raw(`
		SELECT DISTINCT deposit.blockchain_id,
		       asset.id AS chain_asset_id
		  FROM deposit_wallets AS deposit
		  JOIN chain_assets AS asset
		    ON asset.blockchain_id = deposit.blockchain_id
		   -- Every standard this family can sweep. Narrowing it to 'native' once
		   -- made the entire token pipeline unreachable: sessions are the only
		   -- place items come from, so no token item was ever created and every
		   -- stage below simply found no work.
		   AND asset.standard IN ?
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		   AND asset_state.state = 'active'
		   AND asset_state.sweep_enabled
		 WHERE deposit.blockchain_id IN ?
		   AND (? OR NOT EXISTS (
		       SELECT 1 FROM chain_sweep_switches AS switch
		        WHERE switch.blockchain_id = deposit.blockchain_id AND NOT switch.enabled))
		   -- The network's pace: a pass opens only once the asset's newest one started that long ago.
		   AND (? OR NOT EXISTS (
		       SELECT 1
		         FROM chain_sweep_switches AS pace
		         JOIN evm_sweep_sessions AS recent
		           ON recent.blockchain_id = pace.blockchain_id AND recent.chain_asset_id = asset.id
		        WHERE pace.blockchain_id = deposit.blockchain_id AND pace.interval_minutes IS NOT NULL
		          AND recent.created_at > clock_timestamp() - make_interval(mins => pace.interval_minutes)))
		   AND deposit.status = 'active'
		   AND deposit.history_sync_status = 'completed'
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_sessions AS session
		        WHERE session.blockchain_id = deposit.blockchain_id
		          AND session.chain_asset_id = asset.id
		          AND session.completed_at IS NULL
		          AND (session.status IN ('queued','planning')
		               OR session.status = 'planned' AND session.created_at > clock_timestamp() - ?::interval)
		   )
		 ORDER BY deposit.blockchain_id, asset.id
	`, standards, blockchainIDs, manual, manual, followAfter.String()).Scan(&candidates)
	if result.Error != nil {
		return nil, fmt.Errorf("select sweep session candidates: %w", result.Error)
	}
	sort.Slice(candidates, func(left, right int) bool {
		if candidates[left].BlockchainID != candidates[right].BlockchainID {
			return candidates[left].BlockchainID.String() <
				candidates[right].BlockchainID.String()
		}
		return candidates[left].ChainAssetID.String() < candidates[right].ChainAssetID.String()
	})
	return candidates, nil
}

// An active hold keeps its session open: a following session plans none of its wallets while it does.
// An asset whose wallets all skip opens and closes a session every tick; add a backoff if rows matter.
func (s *Store) CompleteFinishedSessions(
	ctx context.Context,
	blockchainIDs []uuid.UUID,
) (int64, error) {
	if s == nil || s.db == nil || ctx == nil || len(blockchainIDs) == 0 {
		return 0, errors.New("invalid EVM sweep session completion request")
	}
	result := s.db.WithContext(ctx).Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_sessions AS session
		   SET completed_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE session.blockchain_id IN ?
		   AND session.status = 'planned'
		   AND session.completed_at IS NULL
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_items AS item
		        WHERE item.session_id = session.id AND item.status = 'queued'
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_fee_reservations AS reservation
		         JOIN evm_sweep_items AS item
		           ON item.id = reservation.evm_sweep_item_id
		        WHERE item.session_id = session.id AND reservation.status = 'active'
		   )
	`, blockchainIDs)
	if result.Error != nil {
		return 0, fmt.Errorf("complete finished sweep sessions: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// Random token on purpose: QueueSession replays by token, so a derived one would return a finished session.
func openSweepSessions(
	ctx context.Context,
	store *Store,
	owner string,
	candidates []sweepSessionCandidate,
) error {
	for _, candidate := range candidates {
		_, err := store.QueueSession(ctx, QueueSessionRequest{
			BlockchainID: candidate.BlockchainID,
			ChainAssetID: candidate.ChainAssetID,
			RequestToken: uuid.New(),
			CreatedBy:    owner,
		})
		if err == nil || errors.Is(err, ErrSessionConflict) ||
			isSweepSessionAlreadyOpen(err) {
			continue
		}
		// Not currently sweepable (stale checkpoint, paused asset) is ordinary; the next tick retries.
		if errors.Is(err, ErrPolicyDrift) || errors.Is(err, ErrPolicyUnavailable) ||
			errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		return err
	}
	return nil
}

// No lock: the reservation path takes them, and the derived token makes racing workers converge.
// Random in a window: a failed observation writes no row, so LIMIT 1 would retry one poison item forever.
// An item whose last plan needs a fee hold the project cannot cover waits here, uncharged, until it can.
func nextReservableSweepItem(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	namespace string,
	standards []models.AssetStandard,
	retryDelay time.Duration,
	waiting []uuid.UUID,
) (sweepReservationCandidate, bool, error) {
	var candidate sweepReservationCandidate
	// Each network's queued items walked in id order (idx_evm_sweep_items_queued, or one sort of their own columns),
	// the gate asked of each as it is reached: a window stops at its size, not at every queued item with its subqueries.
	// A following session's items come first: they are wallets with news, and behind them an earlier session drains.
	result := db.WithContext(ctx).Raw(`
		WITH holdable AS MATERIALIZED (`+sqlfrag.NativeHoldable("account.blockchain_id IN ?")+`)
		SELECT candidate.item_id, candidate.blockchain_id, candidate.standard,
		       candidate.deposit_wallet_id, candidate.chain_asset_id
		  FROM ((
		    SELECT queued.*, false AS following FROM unnest(?::uuid[]) AS network(id) CROSS JOIN LATERAL (
		      SELECT item.id AS item_id, item.blockchain_id, gate.standard,
		             item.deposit_wallet_id, item.chain_asset_id
		        FROM (
		          SELECT item.* FROM evm_sweep_items AS item
		           WHERE item.blockchain_id = network.id AND `+reservableSweepItem+`) AS item
		        `+reservationGateSQL+`
		       ORDER BY item.id
		       LIMIT ?
		    ) AS queued
		     ORDER BY queued.item_id
		     LIMIT ?
		  ) UNION ALL (
		    SELECT later.*, true FROM (
		      SELECT following.id FROM evm_sweep_sessions AS following
		       WHERE following.blockchain_id = ANY (?::uuid[])
		         AND following.status = 'planned' AND following.completed_at IS NULL
		         AND EXISTS (
		             SELECT 1 FROM evm_sweep_sessions AS earlier
		              WHERE earlier.blockchain_id = following.blockchain_id
		                AND earlier.chain_asset_id = following.chain_asset_id
		                AND earlier.status = 'planned' AND earlier.completed_at IS NULL
		                AND earlier.created_at < following.created_at)
		      OFFSET 0) AS following CROSS JOIN LATERAL (
		      SELECT item.id AS item_id, item.blockchain_id, gate.standard,
		             item.deposit_wallet_id, item.chain_asset_id
		        FROM (
		          SELECT item.* FROM evm_sweep_items AS item
		           WHERE item.session_id = following.id AND `+reservableSweepItem+`) AS item
		        `+reservationGateSQL+`
		       ORDER BY item.id
		       LIMIT ?
		    ) AS later
		  )) AS candidate
		 ORDER BY candidate.following DESC, random()
		 LIMIT 1
	`, blockchainIDs,
		uuidArray(blockchainIDs), retryDelay, uuidArray(waiting), standards, namespace,
		sweepReservationCandidateWindow, sweepReservationCandidateWindow,
		uuidArray(blockchainIDs), retryDelay, uuidArray(waiting), standards, namespace,
		sweepReservationCandidateWindow,
	).Scan(&candidate)
	if result.Error != nil {
		return sweepReservationCandidate{}, false, fmt.Errorf(
			"select a reservable sweep item: %w", result.Error,
		)
	}
	if result.RowsAffected == 0 || candidate.ItemID == uuid.Nil {
		return sweepReservationCandidate{}, false, nil
	}
	return candidate, true, nil
}

// A queued item the reservation may take now; binds the retry delay, then the tokens this pass leaves out.
const reservableSweepItem = `item.status = 'queued'
		             AND item.skip_reason_code IS NULL
		             AND item.attempt_count < item.max_attempts
		             AND (
		                 item.last_attempt_at IS NULL OR
		                 item.last_attempt_at <=
		                     clock_timestamp() - CAST(? AS INTERVAL)
		             )
		             -- A token this pass leaves out: unanswered on EVM, not accepted on Tron.
		             AND NOT (item.chain_asset_id = ANY (?::uuid[]))`

// The reservation candidate's gate over item; binds the family's standards, then its namespace.
var reservationGateSQL = `CROSS JOIN LATERAL (
		      SELECT asset.standard
		        FROM evm_sweep_sessions AS session
		        JOIN chain_assets AS asset
		          ON asset.id = session.chain_asset_id
		         AND asset.blockchain_id = session.blockchain_id
		         AND asset.standard IN ?
		        JOIN chain_runtime_identities AS runtime
		          ON runtime.blockchain_id = item.blockchain_id
		         AND runtime.namespace = ?
		        LEFT JOIN holdable ON holdable.blockchain_id = item.blockchain_id
		       WHERE session.id = item.session_id
		         AND session.status = 'planned'
		         AND NOT EXISTS (
		             SELECT 1
		               FROM evm_sweep_fee_reservations AS reservation
		              WHERE reservation.evm_sweep_item_id = item.id
		         )
		         -- A token refusing the treasury's own transfer holds all its wallets, uncharged (holdRefusedTreasuries).
		         AND NOT (asset.standard IN ('evm_erc20', 'tron_trc20') AND EXISTS (
		             SELECT 1
		               FROM treasury_transfer_refusals AS refusal
		              WHERE refusal.blockchain_id = item.blockchain_id
		                AND refusal.chain_asset_id = item.chain_asset_id
		         ))
		         -- The observation's own gate, asked first: a wallet waits out the scanner's back-pressure uncharged.
		         AND ` + reservationScannerReadySQL + `
		         AND NOT COALESCE(` + sqlfrag.SweepPlannedHold("item") + ` > holdable.atomic, FALSE)) AS gate`

// The reservation candidate's scanner gate, over its item, session and runtime.
var reservationScannerReadySQL = `EXISTS (
	SELECT 1
	  FROM chain_sync_checkpoints AS checkpoint
	  ` + familyStreamJoinSQL("stream_family", "runtime") + `
	 WHERE checkpoint.blockchain_id = item.blockchain_id
	   AND checkpoint.stream = stream_family.checkpoint_stream
	   AND checkpoint.allowlist_revision >= session.allowlist_revision
	   AND ` + sqlfrag.HealthyCheckpoint + `)`

// The networks where the scanner's gate holds back a queued item of the candidate's window: back-pressure to name.
func reservationHeldByTheScanner(
	ctx context.Context, db *gorm.DB, blockchainIDs []uuid.UUID, namespace string,
) ([]uuid.UUID, error) {
	var held []uuid.UUID
	if err := db.WithContext(ctx).Raw(`
		SELECT network.id FROM unnest(?::uuid[]) AS network(id)
		 WHERE EXISTS (
		       SELECT 1
		         FROM (SELECT item.* FROM evm_sweep_items AS item
		                WHERE item.blockchain_id = network.id AND item.status = 'queued'
		                  AND item.skip_reason_code IS NULL AND item.attempt_count < item.max_attempts
		                ORDER BY item.id LIMIT ?) AS item
		         JOIN evm_sweep_sessions AS session ON session.id = item.session_id AND session.status = 'planned'
		         JOIN chain_runtime_identities AS runtime
		           ON runtime.blockchain_id = item.blockchain_id AND runtime.namespace = ?
		        WHERE NOT `+reservationScannerReadySQL+`)
		 ORDER BY network.id`, uuidArray(blockchainIDs), sweepReservationCandidateWindow, namespace).
		Scan(&held).Error; err != nil {
		return nil, fmt.Errorf("read whether the scanner holds a sweep reservation back: %w", err)
	}
	return held, nil
}

// Names at INFO the networks a claim's scanner gate held back, so a wait never reads as an idle lane.
func nameScannerWait(message, namespace string, held []uuid.UUID, err error) {
	if err != nil {
		applog.L().Warn("could not read whether the scanner holds the sweep back", "namespace", namespace, "error", err)
		return
	}
	if len(held) > 0 {
		applog.L().Info(message, "namespace", namespace, "network_ids", held)
	}
}

// GORM expands an empty slice to (NULL), which matches nothing, so the list goes as a uuid[] literal.
func uuidArray(ids []uuid.UUID) string {
	rendered := make([]string, 0, len(ids))
	for _, id := range ids {
		rendered = append(rendered, id.String())
	}
	return "{" + strings.Join(rendered, ",") + "}"
}

// The salt must never change: a different salt is a different command, and in-flight ones stop replaying.
func sweepReservationToken(itemID uuid.UUID, salt string) uuid.UUID {
	return uuid.NewSHA1(itemID, []byte(salt))
}

func isSweepSessionAlreadyOpen(err error) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23505" &&
		databaseError.ConstraintName == "uq_evm_sweep_sessions_active_asset"
}

var evmSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardEVMERC20,
}

func (w *SweepWorker) QueueSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.planning.QueueDueEVMSessions(ctx, w.owner, w.networkIDs)
}

// A person's Sweep now on one network: the tick's own gates, past that network's auto sweep switch.
func (w *SweepWorker) QueueSessionsNow(ctx context.Context, networkID uuid.UUID) error {
	if w == nil || ctx == nil || !slices.Contains(w.networkIDs, networkID) {
		return ErrInvalidSweepWorker
	}
	return w.planning.queueDueEVMSessions(ctx, w.owner, []uuid.UUID{networkID}, true)
}

func (s *Store) QueueDueEVMSessions(ctx context.Context, owner string, blockchainIDs []uuid.UUID) error {
	return s.queueDueEVMSessions(ctx, owner, blockchainIDs, false)
}

// Reads the lane's policies first, so a new or changed one opens its session on this tick.
func (s *Store) queueDueEVMSessions(
	ctx context.Context, owner string, blockchainIDs []uuid.UUID, manual bool,
) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	if err := refreshPolicies(ctx, s.policies); err != nil {
		return err
	}
	if _, err := s.CompleteFinishedSessions(ctx, blockchainIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, s.db, blockchainIDs, evmSweepStandards, s.balanceSkipQuietPeriod, manual,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, s, owner, candidates)
}

func (w *SweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.planning.ClaimPlanningForNetworks(
		ctx, w.owner, w.leaseDuration, w.networkIDs,
	)
	if errors.Is(err, ErrNoPlanningSession) {
		// The claim's own scanner gate may have held a session back: named as the locked check below names it.
		if held, err := w.planning.planningHeldByTheScanner(ctx, w.networkIDs); err != nil || !held {
			return err
		}
		err = ErrCheckpointUnavailable
	}
	if errors.Is(err, ErrPolicyUnavailable) {
		return nil
	}
	// The scanner's back-pressure claimed nothing: named, not failed; a real stall shows in the scanner's own signals.
	if errors.Is(err, ErrCheckpointUnavailable) {
		evmoutbound.LogScannerGate(ctx, w.planning.db, w.networkIDs,
			"EVM sweep planning waits for the scanner; the next tick plans")
		return nil
	}
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	err = w.planning.advancePlanning(ctx, *lease, w.planningPageSize, w.planningPages, w.leaseDuration)
	if errors.Is(err, ErrCheckpointUnavailable) {
		// The page refunded its claim.
		evmoutbound.LogScannerGate(ctx, w.planning.db, []uuid.UUID{lease.BlockchainID},
			"EVM sweep planning waits for the scanner; the next tick plans", "session_id", lease.SessionID)
		return nil
	}
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrPolicyDrift) {
		// Ordinary outcomes of a contended or drifting lane, already durably recorded.
		return nil
	}
	return err
}

// Observe, plan and hold in one tick: the three share one freshness window.
func (w *SweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	ctx = identifyOncePerBurst(ctx)
	accepted, waiting := map[uuid.UUID]string{}, []uuid.UUID{}
	if err := w.planning.holdRefusedTreasuries(ctx, w.networkIDs, models.AssetStandardEVMERC20,
		func(ctx context.Context, target treasuryProbeTarget) (bool, error) {
			refused, block, err := w.probeTreasury(ctx, target)
			target.BlockHash = block
			var unanswered *SweepWorkerNodeError
			switch {
			case errors.As(err, &unanswered):
				// Its wallets wait this pass, uncharged, rather than each be observed and asked again.
				waiting = append(waiting, target.ChainAssetID)
				w.warnUnansweredProbe(target, err)
			case err == nil && block != "":
				w.answeredProbe(target)
				if !refused {
					accepted[target.ChainAssetID] = block
				}
			}
			return refused, err
		}); err != nil {
		return err
	}
	candidate, found, err := nextReservableSweepItem(
		ctx, w.planning.db, w.networkIDs, EIP155Profile.Namespace, evmSweepStandards,
		w.retryDelay, waiting,
	)
	if err == nil && !found {
		held, readErr := reservationHeldByTheScanner(ctx, w.planning.db, w.networkIDs, EIP155Profile.Namespace)
		nameScannerWait("sweep reservation waits for the scanner; the next tick reserves", EIP155Profile.Namespace,
			held, readErr)
	}
	if err != nil || !found {
		return err
	}
	network, ok := w.networks[candidate.BlockchainID]
	if !ok {
		return ErrSweepWorkerUnwired
	}
	// A scanner drain opens past the count on this tick's own grid: wait it out, up to half a tick and 5 s.
	_, tick := tasks.Pace(w.retryDelay)
	began := time.Now()
	deadline := began.Add(min(tick/2, evmoutbound.MaxScannerWait))
	err = w.reserveCandidate(ctx, network, candidate, accepted)
	if !errors.Is(err, ErrCheckpointUnavailable) {
		return err
	}
	evmoutbound.LogScannerGate(ctx, w.planning.db, []uuid.UUID{candidate.BlockchainID},
		"an EVM sweep waits for the scanner inside its tick", "item_id", candidate.ItemID)
	for waitOutBackPressure(ctx, err, deadline) {
		err = w.reserveCandidate(ctx, network, candidate, accepted)
	}
	if !errors.Is(err, ErrCheckpointUnavailable) {
		return err
	}
	// Uncharged and named, not failed: a real stall shows in the scanner's own signals.
	evmoutbound.LogScannerGate(ctx, w.planning.db, []uuid.UUID{candidate.BlockchainID},
		"an EVM sweep gave up waiting for the scanner this tick", "item_id", candidate.ItemID,
		"waited", time.Since(began).Round(time.Millisecond))
	return nil
}

func (w *SweepWorker) reserveCandidate(
	ctx context.Context, network SweepWorkerNetwork, candidate sweepReservationCandidate,
	accepted map[uuid.UUID]string,
) error {
	// EVM charges every failure, node outages included, but not the scanner's back-pressure.
	observationID, err := w.observeForStandard(ctx, network, candidate)
	if errors.Is(err, ErrCheckpointUnavailable) {
		return err
	}
	if err != nil {
		return w.planning.chargeSweepItemAttempt(ctx, candidate, err)
	}
	if candidate.Standard == models.AssetStandardEVMERC20 {
		held, err := w.holdAtObservation(ctx, network, observationID, accepted)
		if err != nil || held {
			return err
		}
	}

	planningContext, cancelPlanning := context.WithTimeout(ctx, w.observationTimeout)
	defer cancelPlanning()
	request := ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observationID,
		ReservationToken: sweepReservationToken(candidate.ItemID, evmSweepReservationSalt),
		ReservedBy:       w.owner,
	}
	if candidate.Standard == models.AssetStandardNative {
		_, _, err = w.planning.ReserveLatestNativePlan(
			planningContext, request, network.views.NativePlanning,
		)
	} else {
		_, _, err = w.planning.ReserveLatestERC20Plan(
			planningContext, request, network.views.ERC20Planning,
		)
	}
	if err == nil || errors.Is(err, ErrNoReservablePlan) {
		// Reserved, or the plan said do not sweep and the item is already durably skipped.
		markMoved(ctx)
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) || errors.Is(err, ErrTreasuryHold) {
		// Not charged as an attempt: two assets at one address take turns, and a held token waits.
		return nil
	}
	if errors.Is(err, evmoutbound.ErrInsufficientBalance) || errors.Is(err, ErrCheckpointUnavailable) {
		// The project cannot hold the fee, or the scanner is behind: every wallet waits alike, uncharged.
		return err
	}
	return w.planning.chargeSweepItemAttempt(ctx, candidate, err)
}

const evmSweepReservationSalt = "evm-sweep-reservation:1"

const sweepItemMaxAttemptsReason = "reservation_attempts_exhausted"

// The last attempt skips the item so its session can close; the next round re-enrols the wallet unless the
// same failure set it aside for an operator.
func (s *Store) chargeSweepItemAttempt(
	ctx context.Context,
	candidate sweepReservationCandidate,
	cause error,
) error {
	failureCode, setAsideCode := sweepItemFailureCode(cause), ""
	if sweepItemSpecific(ctx, cause) {
		setAsideCode = quarantine.Code(failureCode, cause)
	}
	if recordErr := s.chargeItemAttempt(ctx, candidate, failureCode, setAsideCode); recordErr != nil {
		return errors.Join(cause, recordErr)
	}
	return cause
}

// Back-pressure, the node or the policy fail every wallet alike and never count; EVM charges outages, but a revert is an answer.
func sweepItemSpecific(ctx context.Context, err error) bool {
	var nativeObservation *NativeObservationRPCError
	var tokenObservation *ERC20ObservationRPCError
	var nativePlanning *NativePlanningRPCError
	var tokenPlanning *ERC20PlanningRPCError
	unanswered := (errors.As(err, &nativeObservation) || errors.As(err, &tokenObservation) ||
		errors.As(err, &nativePlanning) || errors.As(err, &tokenPlanning)) && !evmoutbound.IsTokenRefusal(err)
	for _, shared := range []error{
		ErrPolicyDrift, ErrPolicyUnavailable,
		ErrNativeObservationNode, ErrERC20ObservationNode, ErrNativePlanNode, ErrERC20PlanNode,
		ErrTronObservationNode, ErrTronPlanningNode, ErrTronTRC20PlanNode,
		ErrSolanaObservationNode, ErrSolanaPlanningNode, ErrSolanaSPLPlanNode, ErrXRPLObservationNode,
	} {
		if errors.Is(err, shared) {
			return false
		}
	}
	return !unanswered && !sweepBackPressure(ctx, err) && !quarantine.Transient(err)
}

func sweepItemFailureCode(err error) string {
	var tokenPlanning *ERC20PlanningRPCError
	switch {
	case err == nil:
		return "reservation_failed"
	// The issuer froze the address or paused the token: the name the payout lane gives the same refusal.
	case errors.Is(err, tronoutbound.ErrTransferRefused),
		errors.As(err, &tokenPlanning) && evmoutbound.IsTokenRefusal(err):
		return treasurycustody.TokenRefusesTransfer
	case errors.Is(err, ErrNativeBalanceProjection),
		errors.Is(err, ErrERC20BalanceProjection):
		return "balance_projection_invalid"
	case errors.Is(err, ErrNoNativeObservationItem),
		errors.Is(err, ErrNoERC20ObservationItem):
		return "item_not_observable"
	case errors.Is(err, ErrNativeObservationNode),
		errors.Is(err, ErrERC20ObservationNode):
		return "node_identity_invalid"
	case errors.Is(err, ErrPolicyDrift):
		return "policy_drift"
	case errors.Is(err, ErrPolicyUnavailable),
		errors.Is(err, ErrCheckpointUnavailable):
		return "planning_authority_unavailable"
	default:
		return "reservation_failed"
	}
}

// status = 'queued' is the fence: an item reserved meanwhile affects zero rows.
func (s *Store) chargeItemAttempt(
	ctx context.Context,
	candidate sweepReservationCandidate,
	failureCode string,
	setAsideCode string,
) error {
	itemID := candidate.ItemID
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		strings.TrimSpace(failureCode) == "" {
		return errors.New("invalid EVM sweep item attempt charge")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var charged struct {
			AttemptCount int `gorm:"column:attempt_count"`
			MaxAttempts  int `gorm:"column:max_attempts"`
		}
		result := tx.Raw(`
			UPDATE evm_sweep_items
			   SET attempt_count = attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       failure_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'
			   AND attempt_count < max_attempts
			RETURNING attempt_count, max_attempts
		`, failureCode, itemID).Scan(&charged)
		if result.Error != nil {
			return fmt.Errorf("charge EVM sweep item attempt: %w", result.Error)
		}
		if result.RowsAffected == 1 && setAsideCode != "" {
			if err := quarantine.Fail(tx, quarantine.Item{
				Lane: quarantine.SweepItem, ID: candidate.DepositWalletID,
				BlockchainID: candidate.BlockchainID, ChainAssetID: &candidate.ChainAssetID,
			}, setAsideCode); err != nil {
				return err
			}
		}
		if result.RowsAffected != 1 || charged.AttemptCount < charged.MaxAttempts {
			return nil
		}
		if err := tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'
		`, sweepItemMaxAttemptsReason, itemID).Error; err != nil {
			return fmt.Errorf("exhaust EVM sweep item attempts: %w", err)
		}
		return nil
	})
}

func observeItemForStandard(
	ctx context.Context,
	timeout time.Duration,
	candidate sweepReservationCandidate,
	subject string,
	tokenStandard models.AssetStandard,
	observeNative, observeToken func(context.Context, uuid.UUID) (uuid.UUID, error),
) (uuid.UUID, error) {
	observationContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch candidate.Standard {
	case models.AssetStandardNative:
		return observeNative(observationContext, candidate.ItemID)
	case tokenStandard:
		return observeToken(observationContext, candidate.ItemID)
	}
	return uuid.Nil, fmt.Errorf(
		"%w: %s carries the unsupported standard %q",
		ErrPolicyDrift, subject, candidate.Standard,
	)
}

func observedItemID(id uuid.UUID, err error, absent error) (uuid.UUID, error) {
	if err != nil {
		return uuid.Nil, err
	}
	if id == uuid.Nil {
		return uuid.Nil, absent
	}
	return id, nil
}

func (w *SweepWorker) observeForStandard(
	ctx context.Context,
	network SweepWorkerNetwork,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	return observeItemForStandard(ctx, w.observationTimeout, candidate,
		"an EVM sweep item", models.AssetStandardEVMERC20,
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.planning.ObserveNativeBalance(
				ctx, itemID, network.views.NativeObservation,
			)
			return observedItemID(observation.ID, err, ErrNativeObservationNode)
		},
		func(ctx context.Context, itemID uuid.UUID) (uuid.UUID, error) {
			observation, _, err := w.planning.ObserveERC20Balances(
				ctx, itemID, network.views.ERC20Observation,
			)
			return observedItemID(observation.ID, err, ErrERC20ObservationNode)
		},
	)
}

// On the only path to signing, so it cannot be composed out: every leg signs on a fresh look at its wallet.
func (w *SweepWorker) reobserveLeg(ctx context.Context, network SweepWorkerNetwork, lease PreparationLease) error {
	_, err := w.observeForStandard(ctx, network, sweepReservationCandidate{
		ItemID: lease.ItemID, Standard: legStandard(lease.Kind, models.AssetStandardEVMERC20),
	})
	return err
}

func legStandard(kind string, token models.AssetStandard) models.AssetStandard {
	if kind == "native_transfer" {
		return models.AssetStandardNative
	}
	return token
}
