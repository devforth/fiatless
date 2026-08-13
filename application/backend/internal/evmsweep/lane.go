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

// The front half of a sweep lane, shared by every family.
//
// A sweep only reaches ClaimPreparation after four earlier things happened: a
// session was opened for the project/asset pair, deposit wallets were enrolled
// as items, an item's balance was observed, and a plan with a fee hold was
// committed against that observation. Nothing else creates that work, so a
// worker composed with only the back half claims forever and consolidates
// nothing — which looks exactly like a lane with nothing to sweep.
//
// The two selectors below are the only chain-shaped part, and they differ by
// exactly two values: the CAIP-2 namespace of the network and the asset
// standards that family can sweep. They are parameterised rather than copied
// because both are money-path selectors and a divergence between two copies
// would silently make one family's lane narrower than the other's.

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
// hold sweepable deposits and have no open session.
//
// "Open" is the three pre-terminal statuses AND an unfinished enrolment window.
// Without the completed_at half a planned session occupies its asset forever —
// 'planned' has no successor — so the first tick of the lane would enrol the
// wallets that existed at that instant and no wallet created afterwards would
// ever be swept. See completeFinishedSweepSessions and migration 61.
//
// Every predicate here is load-bearing for reachability, and each has already
// hidden a lane that ran and swept nothing: an asset must be active AND
// sweep_enabled, and a deposit wallet must have finished history sync, because
// a wallet whose history is still pending has no trustworthy confirmed balance
// to sweep from.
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
// session on these networks that has nothing left to do, and returns how many it
// closed. This is what makes sweeping REPEATABLE: until a session's window
// closes, uq_evm_sweep_sessions_active_asset refuses a second session for the
// same asset, and a session can only ever see the wallets that existed when it
// was created (planning_cutoff_at is frozen at creation).
//
// Finished means both halves, and both are re-asserted by the trigger migration
// 61 installs:
//   - no item still 'queued' — an item is reservable only while its session is
//     planned, so closing the window early would strand enrolled deposits with
//     no error anywhere.
//   - no fee reservation still 'active' — a live hold is a signed or broadcast
//     leg whose money has not landed yet.
//
// A hold stuck 'active' therefore stalls its own asset. That is deliberate:
// opening a second session while one is mid-flight would let two sessions plan
// the same address. The stall is bounded by the expired-unsent reaper, which
// releases the hold and skips the item.
//
// ponytail: an asset whose wallets all skip (every balance below the sweep
// threshold) opens and closes one session per poll interval forever — the price
// of re-checking balances, at two rows a tick. A backoff keyed on "the last
// session enrolled nothing" is the fix if the row count ever matters.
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

// openSweepSessions queues one session per candidate and treats every ordinary
// contention or not-currently-sweepable outcome as progress.
//
// # Why the request token is random
//
// A token derived from the candidate and a time bucket looks more careful and is
// worse. QueueSession replays by (project, request_token), so a token that
// repeats within its bucket would return the COMPLETED session from earlier in
// that bucket instead of opening a new one -- and sweeping would silently stop
// for the rest of the bucket. Duplicate suppression does not need the token: the
// database has uq_evm_sweep_sessions_active_asset, a partial unique index over
// (project, blockchain, asset) for exactly the three open statuses. Two racing
// workers therefore produce one session and one 23505, which is handled below.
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
		// A network that is not currently sweepable -- a stale checkpoint, a
		// paused asset, a revision mid-migration -- is an ordinary state, not a
		// worker failure. The next tick tries again.
		if errors.Is(err, ErrPolicyDrift) || errors.Is(err, ErrPolicyUnavailable) ||
			errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		return err
	}
	return nil
}

// nextReservableSweepItem picks one enrolled item that has no fee hold yet.
//
// # Why it takes no lock
//
// The reservation path below takes every lock that matters, and holding a row
// here across two node round trips would pin a transaction open for the whole
// observation and quote. The cost of the race is bounded by making the
// reservation token a function of the item, so two workers that pick the same
// item converge on one reservation instead of creating two.
//
// # Why the pick is random inside a window
//
// A plain `ORDER BY item.id LIMIT 1` starves the lane on one bad item. Nothing
// durable records a FAILED observation -- the row is only written on success --
// so an item that reliably fails (an address whose node balance sits below what
// our ledger confirmed, say) stays queued, sorts first every tick, and no other
// item is ever reached. The lane would look busy and sweep nothing.
//
// Drawing at random from the first N eligible items bounds that: a poison item
// costs roughly one tick in N instead of all of them.
//
// # Why the exhausted and recently-failed are excluded
//
// Randomising the pick bounds how OFTEN a poison item is chosen; it does not
// bound how LONG it lives, and an item that can never be observed used to live
// forever. Migration 61 refuses to close a session that still has a queued item
// and only one session per asset may be open, so a single unobservable wallet
// stopped that asset being swept at all — for every other wallet too, silently.
// Migration 72's attempt_count/max_attempts is what ends it: an item that has
// spent its budget leaves the lane and the round can close. The backoff keeps a
// three-second loop from spending five attempts in fifteen seconds on what may
// be a passing node fault.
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
	`, standards, namespace, blockchainIDs, intervalLiteral(retryDelay),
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

// sweepReservationToken derives the idempotency key from the item.
//
// ReservePlanRequest.ReservationToken is what makes a reservation replayable. A
// random one per attempt would make two workers racing the same item produce two
// DIFFERENT commands, and the second would be refused as a conflict after its
// node calls had already been spent. Deriving it from the item makes the race
// converge instead: both workers issue the same command, and the loser replays
// the winner's reservation.
//
// The salt is per family and must never change for one: a different salt for the
// same item is a different command, so an in-flight reservation would stop
// replaying and be refused as a conflict for as long as the item lives.
func sweepReservationToken(itemID uuid.UUID, salt string) uuid.UUID {
	return uuid.NewSHA1(itemID, []byte(salt))
}

// isSweepSessionAlreadyOpen reports the partial unique index firing, i.e. this
// project/asset already has an open session. It is the expected outcome of two
// workers racing, not an error worth surfacing.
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
// holding sweepable balances on a wired network. It is a no-op for a project
// whose session is still working.
//
// Closing and opening are one tick because they are one decision: a session
// occupies its asset until it finishes, so a lane that only ever opened them
// would sweep each asset exactly once, and one that only closed them would never
// sweep at all. Keeping them together also keeps the schedule at one loop for
// the whole session lifecycle.
func (w *SweepWorker) QueueSessions(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	return w.planning.QueueDueEVMSessions(ctx, w.owner, w.networkIDs)
}

// QueueDueEVMSessions is the whole session tick, and it lives on the store
// because it makes no node call: nothing about closing a finished round or
// opening the next one needs a chain.
//
// It is the lane's real entry point, so it is also the only thing a test can
// drive to prove a SECOND round is proposed at all. The candidate selector is
// what decides that, and a selector that stopped matching would leave every
// other sweep test green while the lane silently swept each asset once.
//
// Tron, Solana and XRPL share ONE opener, chainSweepWorker.QueueSessions,
// which selects candidates by its lane's Standards() instead of the
// evmSweepStandards this one pins. Both openers close finished sessions
// through the same CompleteFinishedSessions call, so no lane can sweep an
// address once and never again.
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
		// The plan said do not sweep -- a zero balance, or a balance below the
		// threshold once the fee is subtracted. The item is already durably
		// skipped by the planning write, so this is progress, not a failure.
		return nil
	}
	if errors.Is(err, ErrAddressLaneBusy) {
		// A withdrawal or an earlier sweep holds this address. Backing off is the
		// entire point of the lane mutex; the next tick picks another item.
		//
		// This is emphatically NOT an attempt: since migration 71 two assets at
		// one address are both enrolled and take turns through this refusal, so
		// charging it would spend the second asset's whole budget waiting for
		// the first — turning a fairness fix back into a starvation bug.
		return nil
	}
	if err != nil {
		return w.chargeSweepItemAttempt(ctx, candidate.ItemID, err)
	}
	return nil
}

const evmSweepReservationSalt = "evm-sweep-reservation:1"

// sweepItemMaxAttemptsReason is the exact skip reason an exhausted item leaves
// behind. Migration 72 explains why exhaustion skips rather than parks.
const sweepItemMaxAttemptsReason = "reservation_attempts_exhausted"

// chargeSweepItemAttempt records one failed reservation attempt against the
// item, skips the item if that was its last, and returns the original failure.
//
// The failure is returned rather than swallowed: the task runner is what makes a
// failing lane visible, and a lane that recorded errors durably while reporting
// success to its supervisor would be the same silent-failure shape this counter
// exists to remove.
//
// ponytail: every failure counts, including a node outage that is nobody's
// fault. The ceiling is churn, not loss — an exhausted item is skipped, its
// round closes, and the next round re-enrols the same wallet with a fresh
// budget, so sweeping resumes by itself when the node does. Splitting
// item-scoped failures from lane-wide ones would avoid the churn and would
// mean guessing which is which; do it when a soak shows the churn matters.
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

// sweepItemFailureCode compresses a reservation failure to the short, stable
// vocabulary the row carries for an operator. It is a diagnosis, never a
// decision: nothing branches on it.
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

// chargeItemAttempt increments one item's durable attempt counter and, when the
// budget is spent, takes it out of the lane.
//
// Both writes are one transaction because they are one decision, and the
// `status = 'queued'` predicate on each is the fence: a concurrent worker that
// reserved this item in the meantime affects zero rows and nothing is charged
// against a live plan.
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

// observeForStandard reads the balances this item's plan will be built from and
// returns the observation's id.
//
// Native and ERC-20 write to different tables -- evm_sweep_balance_observations
// and evm_sweep_erc20_balance_observations -- so there is no shared return type
// to hand back, only the id the planner needs.
func (w *SweepWorker) observeForStandard(
	ctx context.Context,
	network SweepWorkerNetwork,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	observationContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()

	if candidate.Standard == models.AssetStandardNative {
		observation, _, err := w.planning.ObserveNativeBalance(
			observationContext, candidate.ItemID, network.views.NativeObservation,
		)
		if err != nil {
			return uuid.Nil, err
		}
		if observation.ID == uuid.Nil {
			return uuid.Nil, ErrNativeObservationNode
		}
		return observation.ID, nil
	}
	if candidate.Standard != models.AssetStandardEVMERC20 {
		// The selector already filters to these two, so reaching here means an
		// asset changed standard under a running session. Refusing is the only
		// safe answer: every downstream path assumes one of the two shapes.
		return uuid.Nil, fmt.Errorf(
			"%w: an EVM sweep item carries the unsupported standard %q",
			ErrPolicyDrift, candidate.Standard,
		)
	}
	observation, _, err := w.planning.ObserveERC20Balances(
		observationContext, candidate.ItemID, network.views.ERC20Observation,
	)
	if err != nil {
		return uuid.Nil, err
	}
	if observation.ID == uuid.Nil {
		return uuid.Nil, ErrERC20ObservationNode
	}
	return observation.ID, nil
}
