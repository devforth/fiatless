package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// The front half of a sweep lane, shared by every family: a session is opened
// per project/asset pair, deposit wallets are enrolled as items, an item's
// balance is observed, and a plan with a fee hold is committed. Nothing else
// creates the work ClaimPreparation claims. The two selectors below are the
// only chain-shaped part, parameterised by CAIP-2 namespace and sweepable
// standards because both are money-path selectors.

// sweepReservationCandidateWindow bounds the pool one reservation tick draws
// from. See nextReservableSweepItem for why the pick inside it is random.
const sweepReservationCandidateWindow = 50

type sweepSessionCandidate struct {
	ProjectID    uuid.UUID `gorm:"column:project_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
}

type sweepReservationCandidate struct {
	ItemID       uuid.UUID            `gorm:"column:item_id"`
	BlockchainID uuid.UUID            `gorm:"column:blockchain_id"`
	Standard     models.AssetStandard `gorm:"column:standard"`
}

// sweepSessionCandidates lists the project/asset pairs on these networks that
// hold sweepable deposits and have no open session. "Open" is the three
// pre-terminal statuses AND completed_at IS NULL: 'planned' has no successor,
// so without the completed_at half a session would occupy its asset forever and
// no wallet created after it would ever be swept (see CompleteFinishedSessions).
// An asset must be active AND sweep_enabled, and a wallet must have finished
// history sync, or its confirmed balance is not trustworthy.
func sweepSessionCandidates(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	standards []models.AssetStandard,
) ([]sweepSessionCandidate, error) {
	var candidates []sweepSessionCandidate
	result := db.WithContext(ctx).Raw(`
		SELECT DISTINCT deposit.project_id,
		       deposit.blockchain_id,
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
		  JOIN projects AS project
		    ON project.id = deposit.project_id AND project.status = 'active'
		 WHERE deposit.blockchain_id IN ?
		   AND deposit.status = 'active'
		   AND deposit.history_sync_status = 'completed'
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_sessions AS session
		        WHERE session.project_id = deposit.project_id
		          AND session.blockchain_id = deposit.blockchain_id
		          AND session.chain_asset_id = asset.id
		          AND session.status IN ('queued','planning','planned')
		          AND session.completed_at IS NULL
		   )
		 ORDER BY deposit.project_id, deposit.blockchain_id, asset.id
	`, standards, blockchainIDs).Scan(&candidates)
	if result.Error != nil {
		return nil, fmt.Errorf("select sweep session candidates: %w", result.Error)
	}
	sort.Slice(candidates, func(left, right int) bool {
		if candidates[left].ProjectID != candidates[right].ProjectID {
			return candidates[left].ProjectID.String() < candidates[right].ProjectID.String()
		}
		if candidates[left].BlockchainID != candidates[right].BlockchainID {
			return candidates[left].BlockchainID.String() <
				candidates[right].BlockchainID.String()
		}
		return candidates[left].ChainAssetID.String() < candidates[right].ChainAssetID.String()
	})
	return candidates, nil
}

// CompleteFinishedSessions closes the enrolment window of every planned
// session on these networks with no item still 'queued' and no fee reservation
// still 'active', and returns how many it closed. Until the window closes
// uq_evm_sweep_sessions_active_asset refuses a second session for the asset,
// and a session only sees the wallets that existed at its frozen
// planning_cutoff_at. A hold stuck 'active' stalls its asset, and must: a
// second session mid-flight could plan the same address.
// ponytail: an asset whose wallets all skip opens and closes one session per
// poll interval forever, two rows a tick; a backoff keyed on "the last session
// enrolled nothing" is the fix if the row count ever matters.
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

// openSweepSessions queues one session per candidate and treats ordinary
// contention or a not-currently-sweepable network as progress. The request
// token is random: QueueSession replays by (project, request_token), so a token
// derived from a time bucket would return that bucket's already completed
// session instead of opening a new one. Duplicate suppression is
// uq_evm_sweep_sessions_active_asset, which turns two racing workers into one
// session and one 23505.
func openSweepSessions(
	ctx context.Context,
	store *Store,
	owner string,
	candidates []sweepSessionCandidate,
) error {
	for _, candidate := range candidates {
		_, err := store.QueueSession(ctx, QueueSessionRequest{
			ProjectID:    candidate.ProjectID,
			BlockchainID: candidate.BlockchainID,
			ChainAssetID: candidate.ChainAssetID,
			RequestToken: uuid.New(),
			CreatedBy:    owner,
		})
		if err == nil || errors.Is(err, ErrSessionConflict) ||
			isSweepSessionAlreadyOpen(err) {
			continue
		}
		// A network that is not currently sweepable (stale checkpoint, paused
		// asset, revision mid-migration) is an ordinary state; the next tick retries.
		if errors.Is(err, ErrPolicyDrift) || errors.Is(err, ErrPolicyUnavailable) ||
			errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		return err
	}
	return nil
}

// nextReservableSweepItem picks one enrolled item that has no fee hold yet.
// It takes no lock: the reservation path takes every lock that matters, and
// the race is bounded by deriving the reservation token from the item, so two
// workers converge on one reservation. The pick is random inside a window
// because a failed observation writes no row, so `ORDER BY item.id LIMIT 1`
// would retry one poison item forever and reach no other. attempt_count and
// max_attempts bound how long such an item lives (a session cannot close with
// a queued item, and only one session per asset may be open), and the backoff
// keeps a fast loop from spending the budget on one passing node fault.
func nextReservableSweepItem(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	namespace string,
	standards []models.AssetStandard,
	retryDelay time.Duration,
) (sweepReservationCandidate, bool, error) {
	var candidate sweepReservationCandidate
	result := db.WithContext(ctx).Raw(`
		SELECT candidate.item_id, candidate.blockchain_id, candidate.standard
		  FROM (
		      SELECT item.id AS item_id, item.blockchain_id, asset.standard
		        FROM evm_sweep_items AS item
		        JOIN evm_sweep_sessions AS session
		          ON session.id = item.session_id
		         AND session.status = 'planned'
		        JOIN chain_assets AS asset
		          ON asset.id = session.chain_asset_id
		         AND asset.blockchain_id = session.blockchain_id
		         AND asset.standard IN ?
		        JOIN chain_runtime_identities AS runtime
		          ON runtime.blockchain_id = item.blockchain_id
		         AND runtime.namespace = ?
		         AND runtime.activated_at <= clock_timestamp()
		       WHERE item.blockchain_id IN ?
		         AND item.status = 'queued'
		         AND item.skip_reason_code IS NULL
		         AND item.attempt_count < item.max_attempts
		         AND (
		             item.last_attempt_at IS NULL OR
		             item.last_attempt_at <=
		                 clock_timestamp() - CAST(? AS INTERVAL)
		         )
		         AND NOT EXISTS (
		             SELECT 1
		               FROM evm_sweep_fee_reservations AS reservation
		              WHERE reservation.evm_sweep_item_id = item.id
		         )
		       ORDER BY item.id
		       LIMIT ?
		  ) AS candidate
		 ORDER BY random()
		 LIMIT 1
	`, standards, namespace, blockchainIDs, retryDelay,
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

// sweepReservationToken derives the idempotency key from the item, so two
// workers racing the same item issue the same command and the loser replays the
// winner's reservation instead of being refused after its node calls were spent.
// The salt is per family and must never change: a different salt is a different
// command, and an in-flight reservation would stop replaying.
func sweepReservationToken(itemID uuid.UUID, salt string) uuid.UUID {
	return uuid.NewSHA1(itemID, []byte(salt))
}

// isSweepSessionAlreadyOpen reports the partial unique index firing: two
// workers raced, which is expected rather than an error.
func isSweepSessionAlreadyOpen(err error) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23505" &&
		databaseError.ConstraintName == "uq_evm_sweep_sessions_active_asset"
}

// evmSweepStandards are the two asset standards the EIP-155 lane can sweep.
var evmSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardEVMERC20,
}

// QueueSessions closes the sessions that are finished and opens one per project
// holding sweepable balances on a wired network. Closing and opening are one
// tick: a lane that only opened would sweep each asset once, and one that only
// closed would never sweep.
func (w *SweepWorker) QueueSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.planning.QueueDueEVMSessions(ctx, w.owner, w.networkIDs)
}

// QueueDueEVMSessions is the whole session tick; it lives on the store because
// it makes no node call. The account-model lanes share one opener,
// chainSweepWorker.QueueSessions, which selects by its lane's Standards(); both
// openers close finished sessions through CompleteFinishedSessions.
func (s *Store) QueueDueEVMSessions(
	ctx context.Context, owner string, blockchainIDs []uuid.UUID,
) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	if _, err := s.CompleteFinishedSessions(ctx, blockchainIDs); err != nil {
		return err
	}
	candidates, err := sweepSessionCandidates(
		ctx, s.db, blockchainIDs, evmSweepStandards,
	)
	if err != nil {
		return err
	}
	return openSweepSessions(ctx, s, owner, candidates)
}

// PlanNext advances one planning session by one page. It makes no node request:
// enrolment reads deposit wallets, and every balance and fee read happens later,
// per item, under that item's own freshness window.
func (w *SweepWorker) PlanNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	lease, err := w.planning.ClaimPlanningForNetworks(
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
	_, err = w.planning.AdvancePlanningPage(ctx, *lease, w.planningPageSize)
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrPolicyDrift) {
		// Ordinary outcomes of a contended or drifting lane, already durably recorded.
		return nil
	}
	return err
}

// ReserveNext takes one queued item through balance observation, planning and
// the fee hold in one tick, because all three are checked against one
// freshness window at commit.
func (w *SweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	candidate, found, err := nextReservableSweepItem(
		ctx, w.planning.db, w.networkIDs, EIP155Profile.Namespace, evmSweepStandards,
		w.retryDelay,
	)
	if err != nil || !found {
		return err
	}
	network, ok := w.networks[candidate.BlockchainID]
	if !ok {
		return ErrSweepWorkerUnwired
	}

	observationID, err := w.observeForStandard(ctx, network, candidate)
	if err != nil {
		return w.chargeSweepItemAttempt(ctx, candidate.ItemID, err)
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
	if errors.Is(err, ErrNoReservablePlan) {
		// The plan said do not sweep; the item is already durably skipped.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// Another owner holds this address; the next tick picks another item.
		// Not an attempt: two assets at one address take turns through this
		// refusal, so charging it would starve the second asset.
		return nil
	}
	if err != nil {
		return w.chargeSweepItemAttempt(ctx, candidate.ItemID, err)
	}
	return nil
}

const evmSweepReservationSalt = "evm-sweep-reservation:1"

// sweepItemMaxAttemptsReason is the skip reason an exhausted item leaves behind.
const sweepItemMaxAttemptsReason = "reservation_attempts_exhausted"

// chargeSweepItemAttempt records one failed reservation attempt against the
// item, skips the item if that was its last, and returns the original failure
// so the task runner still sees a failing lane.
// ponytail: every failure counts, including a node outage. The ceiling is
// churn, not loss: an exhausted item is skipped, its round closes, and the next
// round re-enrols the wallet with a fresh budget. Split item-scoped failures
// from lane-wide ones when a soak shows the churn matters.
func (w *SweepWorker) chargeSweepItemAttempt(
	ctx context.Context,
	itemID uuid.UUID,
	cause error,
) error {
	if recordErr := w.planning.chargeItemAttempt(
		ctx, itemID, sweepItemFailureCode(cause),
	); recordErr != nil {
		return errors.Join(cause, recordErr)
	}
	return cause
}

// sweepItemFailureCode compresses a reservation failure to the stable operator
// vocabulary on the row. Nothing branches on it.
func sweepItemFailureCode(err error) string {
	switch {
	case err == nil:
		return "reservation_failed"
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

// chargeItemAttempt increments one item's attempt counter and, when the budget
// is spent, skips it. The `status = 'queued'` predicate is the fence: a worker
// that reserved the item meanwhile affects zero rows.
func (s *Store) chargeItemAttempt(
	ctx context.Context,
	itemID uuid.UUID,
	failureCode string,
) error {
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

// observeItemForStandard reads the balances one item's plan is built from,
// under one node timeout, and returns the observation id. The two standards a
// lane sweeps land in different tables, so the id is the only shared return.
// A standard that is neither is an asset that changed standard under a running
// session: every downstream path assumes one of the two shapes, so the only
// safe answer is to refuse. Shared by the EVM, Tron and Solana lanes; XRPL
// sweeps one standard and reads the account reserve in the same call, so it
// keeps its own.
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

// observedItemID rejects a persisted observation that carries no id: the node
// answered, but no evidence was written, and a plan built on that would stand
// on nothing.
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
