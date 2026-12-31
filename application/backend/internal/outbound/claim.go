package outbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const unloadableClaimCode = "withdrawal_not_admitted_for_signing"

// A sweep that no longer loads never will: it ends unsigned and uncharged as this; the planner plans its wallet again.
const (
	SweepNotAdmittedCode    = "sweep_not_admitted"
	SweepNotAdmittedMessage = "the sweep can no longer be signed as planned: its policy, its asset's sweeping, its " +
		"treasury or the money free to move at its address changed"
)

// FOR SHARE, not FOR UPDATE: settlement and reorg lock the withdrawal FOR UPDATE and must not wait on signing.
// assetPredicate is spliced in as SQL: package-level constants only, never input.
// A sweep signs only while its asset's policy row is enabled, locked like the asset's state: an off waits for it. And
// it takes no money held for the shop's answer, but where the answer sent it.
func ExecutionSource(assetPredicate string) string {
	return `
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.state = 'active'
		   AND (withdrawal.kind = 'sweep' OR asset.withdraw_enabled)` + assetPredicate + `
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		   AND native_asset.decimals IS NOT NULL
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		 WHERE withdrawal.id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   -- The asset before its policy, the order the policy doors lock them in. A held payment the shop sent away needs
		   -- none.
		   AND (withdrawal.kind <> 'sweep' OR withdrawal.payment_hold_id IS NOT NULL OR EXISTS (
		       SELECT 1 FROM chain_assets AS swept
		         JOIN chain_sweep_policies AS policy
		           ON policy.chain_asset_id = swept.id AND policy.blockchain_id = swept.blockchain_id AND policy.enabled
		        WHERE swept.id = withdrawal.chain_asset_id AND swept.blockchain_id = withdrawal.blockchain_id
		          FOR SHARE))
		   AND ` + TakesNoHeldMoney(AsWritten) + `
		 FOR SHARE OF withdrawal, asset, signer
		 FOR KEY SHARE OF native_asset
	`
}

// The kinds an instance claims by the key it holds (alias withdrawal): a deposit key signs sweeps, the treasury's
// payouts, and gas top-ups only where its lane checks their destination (Lane.GasTopUps). A sweep of a token the
// treasury cannot send waits: what it moved in would be stranded there. One to the shop's address does not.
func ClaimedKinds(withdrawal string, sweeps, gasTopUps bool) string {
	switch {
	case !sweeps && gasTopUps:
		return ` AND ` + withdrawal + `.kind IN ('payout', 'gas_top_up')`
	case !sweeps:
		return ` AND ` + withdrawal + `.kind = 'payout'`
	}
	return ` AND ` + withdrawal + `.kind = 'sweep'
		   AND NOT EXISTS (
		       SELECT 1 FROM treasury_transfer_refusals AS refusal
		         JOIN chain_assets AS refused ON refused.id = refusal.chain_asset_id
		        WHERE ` + withdrawal + `.payment_hold_id IS NULL AND refusal.blockchain_id = ` + withdrawal + `.blockchain_id
		          AND refusal.chain_asset_id = ` + withdrawal + `.chain_asset_id
		          AND refused.standard <> 'native')`
}

// No open operator case owns the withdrawal (alias). Asked through its intents, whose index leads with the
// withdrawal: none leads with a case's, and a probe by it read the whole case index per candidate.
func NoOpenCase(withdrawal string) string {
	return `NOT EXISTS (
		SELECT 1 FROM signed_transaction_intents AS case_intent
		  JOIN outbound_reconciliation_cases AS parked ON parked.signed_transaction_intent_id = case_intent.id
		 WHERE case_intent.withdrawal_id = ` + withdrawal + `.id
		   AND parked.status NOT IN ('resolved', 'cancelled'))`
}

func ExecutionArgs(lease Lease) []any {
	return []any{lease.WithdrawalID, lease.BlockchainID,
		lease.Owner, lease.FencingToken}
}

// The withdrawal (alias) is due for a claim. An idle check stricter than this would skip claimable work in silence.
func Due(withdrawal string) string {
	return withdrawal + `.status = 'queued'
	   AND (` + withdrawal + `.next_attempt_at IS NULL OR ` + withdrawal + `.next_attempt_at <= clock_timestamp())
	   AND ` + withdrawal + `.attempt_count < ` + withdrawal + `.max_attempts`
}

// A queued payout due for a claim on the lane's networks; binds the lane's namespace, then the networks.
var claimDue = `withdrawals AS candidate
	  JOIN chain_runtime_identities AS runtime
	    ON runtime.blockchain_id = candidate.blockchain_id
	   AND runtime.namespace = ?
	 WHERE candidate.blockchain_id IN ?
	   AND ` + Due("candidate")

// The claim's scanner gate (see Claim).
const claimScannerReady = `EXISTS (
	SELECT 1 FROM chain_sync_checkpoints AS checkpoint
	 WHERE checkpoint.blockchain_id = candidate.blockchain_id
	   AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
	   AND ` + sqlfrag.HealthyCheckpoint + `)`

// A due payout the claim's scanner, recovery or repeat gate holds back is back-pressure, not an idle lane: named at
// INFO. One pass: the scanner gate is asked once per network, and the repeat hold reads its incidents once
// (sqlfrag.NoRepeatHold).
func (s *Store) nameHeldPayouts(ctx context.Context, networkIDs []uuid.UUID, sweeps bool) {
	ctx, cancel := RecordContext(ctx)
	defer cancel()
	var held []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Scanner      bool      `gorm:"column:scanner"`
		Recovery     bool      `gorm:"column:recovery"`
		Sends        bool      `gorm:"column:sends"`
		Repeats      bool      `gorm:"column:repeats"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT candidate.blockchain_id, bool_or(NOT `+claimScannerReady+`) AS scanner,
		       bool_or(candidate.repeats) AS repeats,
		       NOT `+sqlfrag.NoRecoveryHold+` AS recovery, NOT `+sqlfrag.NoPayoutSendHold+` AS sends
		  FROM (SELECT candidate.blockchain_id, bool_or(NOT `+sqlfrag.NoRepeatHold("candidate")+`) AS repeats
		          FROM `+claimDue+ClaimedKinds("candidate", sweeps, s.lane.GasTopUps)+`
		         GROUP BY candidate.blockchain_id) AS candidate
		 GROUP BY candidate.blockchain_id
		 ORDER BY candidate.blockchain_id`, s.lane.Namespace, networkIDs).Scan(&held).Error; err != nil {
		applog.L().Warn("could not read what holds a payout back", "lane", s.lane.Name, "error", err)
		return
	}
	for _, network := range held {
		if network.Scanner {
			applog.L().Info("a payout waits for the scanner; the next tick claims it once the scanner is caught up "+
				"(/readyz names the scanner)", "lane", s.lane.Name, "network_id", network.BlockchainID)
		}
		if network.Recovery {
			applog.L().Info("a payout waits for the open recovery; recovery-status names what it waits for and "+
				"recovery-accept ends it (https://fiatless.devforth.io/operate/run/backups-and-recovery#recovering-after-a-restore)",
				"lane", s.lane.Name, "network_id", network.BlockchainID)
		}
		if network.Sends {
			applog.L().Info("a payout waits for an operator's hold on payout sends; switching Hold sends off on the "+
				"console's Payouts page ends it (https://fiatless.devforth.io/operate/run/backups-and-recovery#holding-payout-sends-for-a-planned-backup)",
				"lane", s.lane.Name, "network_id", network.BlockchainID)
		}
		if network.Repeats {
			applog.L().Info(RepeatHoldWaiting, "lane", s.lane.Name, "network_id", network.BlockchainID)
		}
	}
}

// What a lane logs while a due payout repeats an outflow (sqlfrag.NoRepeatHold).
const RepeatHoldWaiting = "a payout waits: a transaction already paid it exactly, or an equal earlier payout's may still " +
	"land; its console page names the transaction: if it paid this payout, press This transaction paid it " +
	"(https://fiatless.devforth.io/operate/alerts/payouts#withdrawalsnotleavingthequeue)"

type ClaimOptions struct {
	Before func(tx *gorm.DB) error
	// The sweep instance's claim, sweeps alone; otherwise the treasury's, payouts and gas top-ups (ClaimedKinds).
	Sweeps bool
	// Raw SQL ANDed into the candidate subquery; never input.
	CandidateFilter string
	// Commit, not roll back: a rollback undoes the attempt count and re-claims the poison row every cycle.
	ParkUnloadable bool
}

func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	options ClaimOptions, load func(tx *gorm.DB, lease Lease) error,
) (Lease, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 || load == nil {
		return Lease{}, ErrInvalidStore
	}
	var (
		lease      Lease
		unloadable error
		ended      bool
		head       struct {
			ID           uuid.UUID `gorm:"column:id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		}
	)
	err := s.transaction(ctx, func(tx *gorm.DB) error {
		if options.Before != nil {
			if err := options.Before(tx); err != nil {
				return err
			}
		}
		// Locked before it is written, so a claim the database refuses still names its payout.
		if err := tx.Raw(`
			SELECT candidate.id, candidate.blockchain_id
			  FROM `+claimDue+`
			   -- DO NOT SPEND AN ATTEMPT ON A PRECONDITION. A claim
			   -- increments attempt_count, and
			   -- validate_healthy_canonical_checkpoint_for_reservation
			   -- then refuses the reservation outright when the scanner
			   -- is behind the head -- correct back-pressure, we do not
			   -- spend while blind. But the attempt was already spent, so
			   -- a routine restart burned all ten in minutes and
			   -- withdrawalreaper marked a payout
			   -- failed/attempts_exhausted.
			   -- Observed exactly that: a 5 TRX payout died permanently
			   -- because a redeploy left the scanner ~12k blocks behind.
			   --
			   -- So the same condition is asked BEFORE claiming, where it
			   -- makes the withdrawal wait instead of fail. This mirrors
			   -- that trigger clause for clause; the trigger stays the
			   -- authoritative fence, this is only the gate that stops a
			   -- wait from being recorded as a failed delivery.
			   --
			   -- Safe to apply unconditionally: the trigger only fences a
			   -- CANONICAL network, and one of its own disjuncts is an
			   -- activated chain_runtime_identities row -- which the JOIN
			   -- above already requires. Every candidate this query can
			   -- reach is therefore canonical, so this excludes nothing
			   -- the trigger would have admitted.
			   AND `+claimScannerReady+`
			   AND `+quarantine.Filter("candidate.id", "", quarantine.Payout)+`
			   AND `+sqlfrag.NoRecoveryHold+` AND `+sqlfrag.NoPayoutSendHold+` AND `+sqlfrag.NoRepeatHold("candidate")+
			ClaimedKinds("candidate", options.Sweeps, s.lane.GasTopUps)+options.CandidateFilter+`
			 ORDER BY candidate.created_at, candidate.id
			 FOR UPDATE SKIP LOCKED
			 LIMIT 1
		`, s.lane.Namespace, networkIDs).Scan(&head).Error; err != nil {
			return fmt.Errorf("select %s withdrawal claim candidate: %w", s.lane.Name, err)
		}
		if head.ID == uuid.Nil {
			return ErrNoWork
		}
		var claimed struct {
			WithdrawalID uuid.UUID `gorm:"column:id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			Attempts     int64     `gorm:"column:attempt_count"`
			ExpiresAt    time.Time `gorm:"column:lease_expires_at"`
		}
		// ck_withdrawals_queue requires next_attempt_at NULL outside `queued`.
		result := tx.Raw(`
			UPDATE withdrawals AS target
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE target.id = ?
			   -- Read again: a hold committed since the candidate's read holds it.
			   AND `+sqlfrag.NoRecoveryHold+` AND `+sqlfrag.NoPayoutSendHold+` AND `+sqlfrag.NoRepeatHold("target")+`
			RETURNING target.id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseDuration.Microseconds(), head.ID).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim %s withdrawal: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNoWork
		}
		lease = Lease{
			WithdrawalID: claimed.WithdrawalID, BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			Owner: owner, FencingToken: claimed.Fence,
			AttemptCount: claimed.Attempts, ExpiresAt: claimed.ExpiresAt.UTC(),
		}
		if err := load(tx, lease); err != nil {
			// Ended now rather than after every attempt: parked, it would hold the sweeps behind it for each.
			if options.Sweeps && errors.Is(err, ErrNotAdmitted) {
				failed, endErr := s.failUnsigned(tx, lease, SweepNotAdmittedCode, SweepNotAdmittedMessage)
				if endErr != nil {
					return endErr
				}
				ended, unloadable = failed, err
				return nil
			}
			if !options.ParkUnloadable {
				return err
			}
			if parkErr := RequeueClaim(tx, lease.WithdrawalID, lease.FencingToken, leaseDuration, unloadableClaimCode,
				0); parkErr != nil {
				return fmt.Errorf("park the unloadable %s claim: %w", s.lane.Name, parkErr)
			}
			// Committed; see ClaimOptions.ParkUnloadable.
			unloadable = err
			return nil
		}
		return quarantine.Clear(tx, quarantine.Payout, nil, lease.WithdrawalID)
	})
	if errors.Is(err, ErrNoWork) && head.ID == uuid.Nil {
		s.nameHeldPayouts(ctx, networkIDs, options.Sweeps)
	}
	// A claim that rolled back spent nothing and leaves the same payout first in line, so it is counted apart; one a
	// hold took before its write is no refusal.
	if err != nil && head.ID != uuid.Nil && !quarantine.Transient(err) && !errors.Is(err, ErrStateConflict) &&
		!errors.Is(err, ErrNoWork) {
		if failErr := quarantine.Fail(s.db.WithContext(ctx), quarantine.Item{
			Lane: quarantine.Payout, ID: head.ID, BlockchainID: head.BlockchainID,
		}, payoutClaimCode(err)); failErr != nil {
			return Lease{}, errors.Join(err, failErr)
		}
	}
	if err != nil {
		return Lease{}, err
	}
	if ended {
		applog.L().Info("a sweep that no longer loads ended unsigned and uncharged; the planner plans its wallet again",
			"lane", s.lane.Name, "withdrawal_id", head.ID, "failure_code", SweepNotAdmittedCode, "cause", unloadable)
		return Lease{}, ErrNoWork
	}
	if unloadable != nil {
		return Lease{}, unloadable
	}
	return lease, nil
}

func payoutClaimCode(err error) string {
	if errors.Is(err, ErrNotAdmitted) {
		return unloadableClaimCode
	}
	return quarantine.Code("payout_claim_refused", err)
}

// Claim matches only `queued`, so a cycle that signed nothing must release or the row strands.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil || retryDelay < 0 {
		return ErrInvalidStore
	}
	if code == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	// Detached: a cycle its deadline cut must not leave the claim to wait out its lease.
	ctx, cancel := RecordContext(ctx)
	defer cancel()
	return s.transaction(ctx, func(tx *gorm.DB) error {
		return s.releaseClaim(tx, lease, retryDelay, code, 0)
	})
}

// Refuses while this fence has a signed intent: that tx may be includable, so the absence proof owns the row.
// Scoped to the fence, not the withdrawal: an earlier episode's intent is already resolved.
func (s *Store) ReleaseUnsignedClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	return s.releaseUnsigned(ctx, lease, retryDelay, code, 0)
}

// The deferral of a claim whose cycle its deadline or a stop cut before signing finished.
const SigningInterruptedCode = "signing_interrupted"

// The deferral of a claim whose network fee at today's price is above what the lane may sign.
const FeeAboveLimitCode = "network_fee_above_limit"

// Signing again gave bytes this network already holds (uq_signed_transaction_intents_network_bytes): nothing new to send.
func IsSameSignedBytes(err error) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23505" &&
		databaseError.ConstraintName == "uq_signed_transaction_intents_network_bytes"
}

// Back-pressure: nothing was sent, so the attempt is refunded.
func (s *Store) DeferUnsignedClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	return s.releaseUnsigned(ctx, lease, retryDelay, code, 1)
}

func (s *Store) releaseUnsigned(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string, refund int,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil || retryDelay < 0 {
		return ErrInvalidStore
	}
	if code == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	ctx, cancel := RecordContext(ctx)
	defer cancel()
	return s.transaction(ctx, func(tx *gorm.DB) error {
		if signed, err := s.signedUnderFence(tx, lease); err != nil {
			return err
		} else if signed {
			return ErrClaimSigned
		}
		return s.releaseClaim(tx, lease, retryDelay, code, refund)
	})
}

// This claim signed something, which may be out: only its lane's proof frees the row. The payout's lock comes first: a
// signing of this claim whose commit is still in flight holds it, and is read once it ends.
func (s *Store) signedUnderFence(tx *gorm.DB, lease Lease) (bool, error) {
	if err := tx.Exec(`SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, lease.WithdrawalID).Error; err != nil {
		return false, fmt.Errorf("lock the %s withdrawal its claim gives back: %w", s.lane.Name, err)
	}
	var intents int64
	if err := tx.Raw(`
		SELECT count(*) FROM signed_transaction_intents
		 WHERE withdrawal_id = ? AND withdrawal_fencing_token = ?
	`, lease.WithdrawalID, lease.FencingToken).Scan(&intents).Error; err != nil {
		return false, fmt.Errorf("count this claim's signed %s intents: %w", s.lane.Name, err)
	}
	return intents > 0, nil
}

// Waits out a send an earlier fence signed; retrying sooner only spends attempts.
const unprovenSendRetryDelay = time.Minute

// A payout the node's dry run answered "not now", or the treasury is short for, waits this long, so the payouts behind it
// are claimed meanwhile.
const NotNowRetryDelay = time.Minute

// Refuses while this fence has signed; an earlier fence's holds go only once its send is proven absent.
func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	message = strings.TrimSpace(message)
	if code == "" || message == "" || len(message) > 500 {
		return fmt.Errorf("%w: a safe failure code and message are required", ErrInvalidStore)
	}
	ctx, cancel := RecordContext(ctx)
	defer cancel()
	return s.transaction(ctx, func(tx *gorm.DB) error {
		_, err := s.failUnsigned(tx, lease, code, message)
		return err
	})
}

// false: an earlier fence's send may still land, so the claim went back to wait for its proof instead.
func (s *Store) failUnsigned(tx *gorm.DB, lease Lease, code, message string) (bool, error) {
	if signed, err := s.signedUnderFence(tx, lease); err != nil {
		return false, err
	} else if signed {
		return false, ErrClaimSigned
	}
	// Never absent once an EVM or Bitcoin send is signed: its holds wait for an operator.
	var held struct {
		Holding bool `gorm:"column:holding"`
		Signed  bool `gorm:"column:signed"`
		Absent  bool `gorm:"column:absent"`
	}
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM withdrawal_reservations AS hold
		                WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS holding,
		       EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
		                WHERE intent.withdrawal_id = withdrawal.id) AS signed,
		       signed_sends_are_provably_absent(withdrawal.id, withdrawal.blockchain_id) AS absent
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
	`, lease.WithdrawalID).Scan(&held).Error; err != nil {
		return false, fmt.Errorf("read the %s withdrawal's earlier sends: %w", s.lane.Name, err)
	}
	if (held.Holding || held.Signed) && !held.Absent {
		return false, s.releaseClaim(tx, lease, unprovenSendRetryDelay, code, 0)
	}
	if held.Holding {
		if _, err := ReleaseHolds(tx, lease.WithdrawalID, lease.Owner, code); err != nil {
			return false, err
		}
	}
	if err := FailClaim(tx, lease.WithdrawalID, lease.FencingToken, code, message); err != nil {
		return false, fmt.Errorf("fail the %s withdrawal before signing: %w", s.lane.Name, err)
	}
	return true, nil
}

func (s *Store) releaseClaim(tx *gorm.DB, lease Lease, retryDelay time.Duration, code string, refund int) error {
	if err := RequeueClaim(tx, lease.WithdrawalID, lease.FencingToken, retryDelay, code, refund); err != nil {
		return fmt.Errorf("release the %s withdrawal claim: %w", s.lane.Name, err)
	}
	return nil
}

// Ends the claim at this fence back in the queue; a wait refunds the attempt it took. The code replaces whatever the row
// named before and is never a raw error: the column is surfaced.
func RequeueClaim(
	tx *gorm.DB, withdrawalID uuid.UUID, fence int64, retryDelay time.Duration, code string, refund int,
) error {
	requeued := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       attempt_count = attempt_count - ?,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), refund, code, withdrawalID, fence)
	if requeued.Error != nil {
		return requeued.Error
	}
	if requeued.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// Fails the claim at this fence for good: its caller knows that nothing signed for it can land. The code and
// message are shown to the merchant, so never a raw error.
func FailClaim(tx *gorm.DB, withdrawalID uuid.UUID, fence int64, code, message string) error {
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = ?,
		       next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, code, message, code, withdrawalID, fence)
	if failed.Error != nil {
		return failed.Error
	}
	if failed.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}
