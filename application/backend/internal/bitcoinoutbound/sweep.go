package bitcoinoutbound

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// Withdrawals spend only the treasury, so without this sweep every payout reports insufficient funds.

var (
	ErrNoSweepWork      = errors.New("no Bitcoin consolidation is ready")
	ErrSweepConflict    = errors.New("Bitcoin sweep state changed underneath the worker")
	ErrSweepNotSettled  = errors.New("no Bitcoin consolidation is ready to settle")
	ErrInvalidSweepPlan = errors.New("invalid Bitcoin consolidation plan")
)

type SweepRun struct {
	ID              uuid.UUID
	BlockchainID    uuid.UUID
	ChainAssetID    uuid.UUID
	TreasuryAddress string
	Owner           string
	FencingToken    int64
	ReservationID   *uuid.UUID
	// The held payment it sends to the address its shop named, TreasuryAddress then.
	PaymentHoldID *uuid.UUID
}

type PreparedSweep struct {
	RunID         uuid.UUID
	IntentID      uuid.UUID
	ReservationID uuid.UUID
	// Opened before the bytes reach a node; the token makes recording an outcome exclusive.
	AttemptID    uuid.UUID
	AttemptToken uuid.UUID
	TxID         string
	InputSat     int64
	TreasurySat  int64
	FeeSat       int64
	signedBytes  []byte
}

// A rebroadcast resends these exact bytes.
func (p PreparedSweep) SignedBytes() []byte { return p.signedBytes }

type SweepPolicy struct {
	MinimumSweepSat int64
	ProviderID      string
}

// ErrNoSweepWork when a run is already in flight (one per network); ErrNothingToConsolidate unless the coins its claim
// would take reach minimumSat.
func (s *Store) OpenSweep(
	ctx context.Context, network SweepNetwork, owner string, minimumSat int64,
) (uuid.UUID, error) {
	if s == nil || s.db == nil || ctx == nil {
		return uuid.Nil, ErrInvalidStore
	}
	if err := network.validate(); err != nil {
		return uuid.Nil, err
	}
	if strings.TrimSpace(owner) == "" {
		return uuid.Nil, fmt.Errorf("%w: a sweep owner is required", ErrInvalidStore)
	}
	runID := uuid.New()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := retireExhaustedSweeps(tx, network.BlockchainID); err != nil {
			return err
		}
		if reaches, err := bitcoinutxo.ConsolidationReaches(
			tx, network.BlockchainID, network.TreasuryAddress, minimumSat); err != nil || !reaches {
			return cmp.Or(err, bitcoinutxo.ErrNothingToConsolidate)
		}
		result := tx.Exec(`
			INSERT INTO bitcoin_sweep_runs (
				id, blockchain_id, chain_asset_id, status,
				treasury_address, next_attempt_at, created_by)
			VALUES (?, ?, ?, 'queued', ?, clock_timestamp(), ?)
			ON CONFLICT DO NOTHING
		`, runID, network.BlockchainID, network.ChainAssetID,
			network.TreasuryAddress, owner)
		if result.Error != nil {
			return fmt.Errorf("open a Bitcoin consolidation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNoSweepWork
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return runID, nil
}

// A run out of attempts that holds no coins gives the network's only slot back, and a held payment's its answer.
func retireExhaustedSweeps(db *gorm.DB, networkID uuid.UUID) error {
	if err := db.Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'failed', failure_code = 'attempts_exhausted', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND reservation_id IS NULL
		   AND attempt_count >= max_attempts
		   AND (status = 'queued' OR
		        (status = 'signing' AND lease_expires_at <= clock_timestamp()))
	`, networkID).Error; err != nil {
		return fmt.Errorf("retire an exhausted Bitcoin consolidation: %w", err)
	}
	return nil
}

// No row reads as on.
func (s *Store) AutoSweepOff(ctx context.Context, networkID uuid.UUID) (bool, error) {
	if s == nil || s.db == nil || ctx == nil {
		return false, ErrInvalidStore
	}
	var off bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (SELECT 1 FROM chain_sweep_switches WHERE blockchain_id = ? AND NOT enabled)`, networkID).
		Scan(&off).Error; err != nil {
		return false, fmt.Errorf("read the network's auto sweep: %w", err)
	}
	return off, nil
}

// The network's pace: its newest consolidation started less than its interval ago.
func (s *Store) SweepIntervalHeld(ctx context.Context, networkID uuid.UUID) (bool, error) {
	if s == nil || s.db == nil || ctx == nil {
		return false, ErrInvalidStore
	}
	var held bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		    SELECT 1
		      FROM chain_sweep_switches AS pace
		      JOIN bitcoin_sweep_runs AS run ON run.blockchain_id = pace.blockchain_id
		     WHERE pace.blockchain_id = ? AND pace.interval_minutes IS NOT NULL AND run.payment_hold_id IS NULL
		       AND run.created_at > clock_timestamp() - make_interval(mins => pace.interval_minutes))`, networkID).
		Scan(&held).Error; err != nil {
		return false, fmt.Errorf("read the network's auto sweep interval: %w", err)
	}
	return held, nil
}

// A claimed run whose coins can no longer reach the minimum, dust alone or none, ends as below_sweep_minimum with its
// attempt refunded: no fee rate would send it, and the next open waits for coins that reach it.
func (s *Store) RetireSweepBelowMinimum(ctx context.Context, run SweepRun, minimumSat int64) (bool, error) {
	if s == nil || s.db == nil || ctx == nil || run.ID == uuid.Nil {
		return false, ErrInvalidStore
	}
	retired := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		reaches, err := bitcoinutxo.ConsolidationReaches(tx, run.BlockchainID, run.TreasuryAddress, minimumSat)
		if err != nil || reaches {
			return err
		}
		if err := failUnsignedSweep(tx, run, "below_sweep_minimum"); err != nil {
			return err
		}
		retired = true
		return nil
	})
	return retired, err
}

// Ends the claimed run, which signed nothing, with its attempt refunded.
func failUnsignedSweep(db *gorm.DB, run SweepRun, code string) error {
	result := db.Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'failed', failure_code = ?, next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       attempt_count = GREATEST(attempt_count - 1, 0), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ? AND reservation_id IS NULL`,
		code, run.ID, run.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("end the unsigned Bitcoin consolidation as %s: %w", code, result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepConflict
	}
	return nil
}

type SweepNetwork struct {
	BlockchainID    uuid.UUID
	ChainAssetID    uuid.UUID
	TreasuryAddress string
}

func (n SweepNetwork) validate() error {
	if n.BlockchainID == uuid.Nil || n.ChainAssetID == uuid.Nil {
		return fmt.Errorf("%w: a sweep needs a network and an asset", ErrInvalidStore)
	}
	if strings.TrimSpace(n.TreasuryAddress) == "" {
		return fmt.Errorf("%w: a sweep needs a treasury address", ErrInvalidStore)
	}
	return nil
}

func (s *Store) ClaimSweep(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*SweepRun, error) {
	if s == nil || s.db == nil || ctx == nil || strings.TrimSpace(owner) == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 {
		return nil, ErrInvalidStore
	}
	var run *SweepRun
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var claimed struct {
			ID              uuid.UUID  `gorm:"column:id"`
			BlockchainID    uuid.UUID  `gorm:"column:blockchain_id"`
			ChainAssetID    uuid.UUID  `gorm:"column:chain_asset_id"`
			TreasuryAddress string     `gorm:"column:treasury_address"`
			Fence           int64      `gorm:"column:lease_fencing_token"`
			ReservationID   *uuid.UUID `gorm:"column:reservation_id"`
			PaymentHoldID   *uuid.UUID `gorm:"column:payment_hold_id"`
		}
		// Also retakes `signing` under a lapsed lease, and `broadcast` once a resend is due and nothing landed.
		// Signed coins never go back unproven, so a run holding them is re-driven past its budget.
		result := tx.Raw(`
			UPDATE bitcoin_sweep_runs AS target
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ?),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = CASE WHEN picked.free THEN target.attempt_count
			                            ELSE LEAST(target.attempt_count + 1, target.max_attempts) END,
			       last_attempt_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			  FROM (
			      SELECT candidate.id,
			             -- A resend of accepted bytes, or a retry of a send the node did not decide, is no delivery.
			             candidate.status = 'broadcast' OR COALESCE((
			                 SELECT attempt.status = 'ambiguous' OR attempt.safe_error_code = ?
			                   FROM bitcoin_sweep_broadcast_attempts AS attempt
			                  WHERE attempt.run_id = candidate.id
			                  ORDER BY attempt.started_at DESC, attempt.id DESC
			                  LIMIT 1), FALSE) AS free
			        FROM bitcoin_sweep_runs AS candidate
			       WHERE candidate.blockchain_id IN ? AND candidate.status IN ('queued', 'signing', 'broadcast')
			         -- The send hold holds sweeps too, as the recovery hold does.
			         AND `+sqlfrag.NoRecoveryHold+` AND `+sqlfrag.NoPayoutSendHold+`
			         AND (
			             (candidate.status = 'queued' AND
			              candidate.attempt_count < candidate.max_attempts AND
			              (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp()))
			             OR
			             (candidate.status = 'signing' AND
			              candidate.lease_expires_at <= clock_timestamp() AND
			              (candidate.reservation_id IS NOT NULL OR
			               candidate.attempt_count < candidate.max_attempts))
			             OR
			             (candidate.status = 'broadcast' AND
			              (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp()) AND
			              NOT EXISTS (
			                  SELECT 1
			                    FROM bitcoin_sweep_intents AS version
			                    JOIN chain_transactions AS landed
			                      ON landed.blockchain_id = version.blockchain_id
			                     AND landed.tx_hash = version.txid
			                     AND landed.state <> 'reverted'
			                   WHERE version.run_id = candidate.id))
			         )
			         -- A held payment that may not leave yet keeps no other run waiting.
			         AND (candidate.payment_hold_id IS NULL OR candidate.reservation_id IS NOT NULL
			              OR `+sqlfrag.BitcoinReturnMayGo("candidate")+`)
			       ORDER BY candidate.created_at
			       LIMIT 1
			         FOR UPDATE SKIP LOCKED
			  ) AS picked
			 WHERE target.id = picked.id
			 RETURNING target.id, target.blockchain_id,
			           target.chain_asset_id, target.treasury_address,
			           target.lease_fencing_token, target.reservation_id, target.payment_hold_id
		`, owner, leaseDuration.Seconds(), sweepNodeNotReady, networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim a Bitcoin consolidation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNoSweepWork
		}
		run = &SweepRun{
			ID: claimed.ID, BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			TreasuryAddress: claimed.TreasuryAddress, Owner: owner,
			FencingToken: claimed.Fence, ReservationID: claimed.ReservationID, PaymentHoldID: claimed.PaymentHoldID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

// An existing reservation is reused: a retry must spend the same outpoints.
func (s *Store) PrepareSweep(
	ctx context.Context, run SweepRun, signer *TreasurySigner,
	feeRateSatPerVByte int64, policy SweepPolicy,
) (PreparedSweep, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
		return PreparedSweep{}, ErrInvalidStore
	}
	if feeRateSatPerVByte <= 0 {
		return PreparedSweep{}, fmt.Errorf(
			"%w: a positive fee rate is required", ErrInvalidSweepPlan)
	}
	if err := policy.validate(signer, run); err != nil {
		return PreparedSweep{}, err
	}
	var prepared PreparedSweep
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		prepared, err = s.signSweep(tx, run, signer, feeRateSatPerVByte, policy)
		return err
	})
	if err != nil {
		return PreparedSweep{}, err
	}
	return prepared, nil
}

func (policy SweepPolicy) validate(signer *TreasurySigner, run SweepRun) error {
	if strings.TrimSpace(policy.ProviderID) == "" {
		return fmt.Errorf(
			"%w: a provider is required to open a send attempt", ErrInvalidSweepPlan)
	}
	// A held payment's run pays the address its answer names, read as it is signed (heldCoins).
	if run.PaymentHoldID == nil && signer.TreasuryAddress() != run.TreasuryAddress {
		return fmt.Errorf(
			"%w: the signer holds %s but the run sweeps to %s",
			ErrInvalidSweepPlan, signer.TreasuryAddress(), run.TreasuryAddress)
	}
	return nil
}

func (s *Store) signSweep(
	tx *gorm.DB, run SweepRun, signer *TreasurySigner,
	feeRateSatPerVByte int64, policy SweepPolicy,
) (PreparedSweep, error) {
	treasuryScript, err := signer.ScriptFor(run.TreasuryAddress)
	if err != nil {
		return PreparedSweep{}, fmt.Errorf("%w: %v", ErrInvalidSweepPlan, err)
	}
	var held *bitcoinutxo.HeldCoins
	if run.PaymentHoldID != nil {
		policy.MinimumSweepSat = 0
		if held, err = heldCoins(tx, run.ID); err != nil {
			return PreparedSweep{}, err
		}
	}
	reservation, err := s.sweepReservation(
		tx, run, treasuryScript, feeRateSatPerVByte, policy, held)
	if err != nil {
		return PreparedSweep{}, err
	}

	signed, err := signer.SignReserved(SigningPlan{
		Coins:           reservation.Coins,
		RecipientScript: treasuryScript,
		RecipientSat:    reservation.ReservedSat - reservation.FeeSat,
		// No change output: change would leave coins on a deposit address.
		ChangeScript: nil, ChangeSat: 0,
	})
	if err != nil {
		return PreparedSweep{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
	}
	// Catches a signer that changed an output; the relay-floor CHECK covers rate and size.
	if signed.FeeSat != reservation.FeeSat {
		return PreparedSweep{}, fmt.Errorf(
			"%w: signer computed a %d sat fee but the reservation holds %d",
			ErrSigningFailed, signed.FeeSat, reservation.FeeSat)
	}

	// Bytes and attempt persist before the send: once confirmed, re-signing is refused, so resending is the only recovery.
	intentID := uuid.New()
	digest := sha256.Sum256(signed.Wire)
	if err := tx.Exec(`
		INSERT INTO bitcoin_sweep_intents (
			id, run_id, blockchain_id, reservation_id, txid,
			input_count, input_total_sat, treasury_sat, fee_sat,
			treasury_script, fee_rate_sat_per_vbyte, estimated_vsize,
			signed_transaction_bytes, signed_transaction_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, intentID, run.ID, run.BlockchainID, reservation.ID,
		signed.TxID, len(reservation.Coins), reservation.ReservedSat,
		reservation.ReservedSat-reservation.FeeSat, reservation.FeeSat,
		treasuryScript, feeRateSatPerVByte, signed.VSize,
		signed.Wire, digest[:]).Error; err != nil {
		return PreparedSweep{}, fmt.Errorf("record the Bitcoin sweep intent: %w", err)
	}

	prepared := PreparedSweep{
		RunID: run.ID, IntentID: intentID, ReservationID: reservation.ID,
		TxID: signed.TxID, InputSat: reservation.ReservedSat,
		TreasurySat: reservation.ReservedSat - reservation.FeeSat,
		FeeSat:      reservation.FeeSat, signedBytes: signed.Wire,
	}
	return prepared, openSweepAttempt(tx, run, policy, &prepared)
}

func openSweepAttempt(tx *gorm.DB, run SweepRun, policy SweepPolicy, prepared *PreparedSweep) error {
	// A lapsed claim's send that committed after the stranded close is closed unknown here, under this claim's fence.
	if err := tx.Exec(`
		UPDATE bitcoin_sweep_broadcast_attempts
		   SET status = 'ambiguous', safe_error_code = 'send_outcome_unknown',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE run_id = ? AND status = 'started' AND run_fencing_token < ?
	`, run.ID, run.FencingToken).Error; err != nil {
		return fmt.Errorf("close the lapsed claims' Bitcoin sweep sends: %w", err)
	}
	prepared.AttemptID, prepared.AttemptToken = uuid.New(), uuid.New()
	if err := tx.Exec(`
		INSERT INTO bitcoin_sweep_broadcast_attempts (
			id, run_id, sweep_intent_id, blockchain_id, attempt_token,
			run_fencing_token, provider, worker_id, status, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'started', clock_timestamp())
	`, prepared.AttemptID, run.ID, prepared.IntentID, run.BlockchainID,
		prepared.AttemptToken, run.FencingToken, policy.ProviderID,
		run.Owner).Error; err != nil {
		return fmt.Errorf("open the Bitcoin sweep send attempt: %w", err)
	}
	return nil
}

const (
	// A dropped consolidation goes out again this often; the same inputs cannot confirm twice.
	sweepRebroadcastInterval = 30 * time.Minute
	// A version still off chain this long is replaced once the estimate rises above its rate.
	sweepRepriceAfter = 2 * time.Hour
)

// Needs no fee estimate: the stored bytes go out again unless the node refused them or they went stale
// while the estimate rose, and then the same coins are signed dearer.
func (s *Store) RedriveSweep(
	ctx context.Context, run SweepRun, signer *TreasurySigner,
	feeRateSatPerVByte int64, policy SweepPolicy,
) (PreparedSweep, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil || run.ReservationID == nil {
		return PreparedSweep{}, ErrInvalidStore
	}
	if err := policy.validate(signer, run); err != nil {
		return PreparedSweep{}, err
	}
	var prepared PreparedSweep
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var latest struct {
			ID          uuid.UUID `gorm:"column:id"`
			TxID        string    `gorm:"column:txid"`
			InputSat    int64     `gorm:"column:input_total_sat"`
			TreasurySat int64     `gorm:"column:treasury_sat"`
			FeeSat      int64     `gorm:"column:fee_sat"`
			TopRate     int64     `gorm:"column:top_rate"`
			Wire        []byte    `gorm:"column:signed_transaction_bytes"`
			Digest      []byte    `gorm:"column:signed_transaction_sha256"`
			Refused     bool      `gorm:"column:refused"`
			Stale       bool      `gorm:"column:stale"`
		}
		result := tx.Raw(`
			SELECT version.id, version.txid, version.input_total_sat, version.treasury_sat,
			       version.fee_sat,
			       (SELECT max(other.fee_rate_sat_per_vbyte) FROM bitcoin_sweep_intents AS other
			         WHERE other.run_id = run.id) AS top_rate,
			       version.signed_transaction_bytes, version.signed_transaction_sha256,
			       COALESCE((SELECT sent.status = 'rejected'
			                   FROM bitcoin_sweep_broadcast_attempts AS sent
			                  WHERE sent.sweep_intent_id = version.id
			                  ORDER BY sent.started_at DESC, sent.id DESC
			                  LIMIT 1), FALSE) AS refused,
			       version.created_at <= clock_timestamp() - make_interval(secs => ?) AS stale
			  FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_sweep_intents AS version
			    ON version.run_id = run.id AND version.reservation_id = run.reservation_id
			 WHERE run.id = ? AND run.status = 'signing' AND run.lease_fencing_token = ?
			 ORDER BY version.created_at DESC, version.id DESC
			 LIMIT 1
			   FOR UPDATE OF run
		`, sweepRepriceAfter.Seconds(), run.ID, run.FencingToken).Scan(&latest)
		if result.Error != nil {
			return fmt.Errorf("load the Bitcoin consolidation to re-drive: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrSweepConflict
		}

		// Only dearer than every version: the same rate would sign the same bytes, and a cheaper one cannot replace them.
		if feeRateSatPerVByte > latest.TopRate && (latest.Refused || latest.Stale) {
			repriced, err := s.signSweep(tx, run, signer, feeRateSatPerVByte, policy)
			if !errors.Is(err, bitcoinutxo.ErrNotWorthSweeping) && !errors.Is(err, ErrReturnWaits) {
				prepared = repriced
				return err
			}
		}

		// The bytes come back out of the database here, so the digest is checked.
		if digest := sha256.Sum256(latest.Wire); !bytes.Equal(digest[:], latest.Digest) {
			return fmt.Errorf(
				"%w: stored Bitcoin consolidation %s does not match its recorded digest",
				ErrSweepConflict, run.ID)
		}
		prepared = PreparedSweep{
			RunID: run.ID, IntentID: latest.ID, ReservationID: *run.ReservationID,
			TxID: latest.TxID, InputSat: latest.InputSat, TreasurySat: latest.TreasurySat,
			FeeSat: latest.FeeSat, signedBytes: latest.Wire,
		}
		return openSweepAttempt(tx, run, policy, &prepared)
	})
	if err != nil {
		return PreparedSweep{}, err
	}
	return prepared, nil
}

func (s *Store) sweepReservation(
	tx *gorm.DB, run SweepRun, treasuryScript []byte,
	feeRateSatPerVByte int64, policy SweepPolicy, held *bitcoinutxo.HeldCoins,
) (*bitcoinutxo.Reservation, error) {
	if run.ReservationID == nil {
		reservation, err := bitcoinutxo.ReserveConsolidationTx(
			tx, bitcoinutxo.ConsolidationRequest{
				BlockchainID: run.BlockchainID, TreasuryScript: treasuryScript, TreasuryAddress: run.TreasuryAddress,
				FeeRateSatPerVByte: feeRateSatPerVByte,
				MinimumSweepSat:    policy.MinimumSweepSat,
				Held:               held,
				Owner:              run.Owner,
			})
		if err != nil {
			return nil, err
		}
		// Bind the coins to the run now, or nothing would ever release them.
		result := tx.Exec(`
			UPDATE bitcoin_sweep_runs
			   SET reservation_id = ?, updated_at = clock_timestamp()
			 WHERE id = ? AND lease_fencing_token = ? AND status = 'signing'
			   AND reservation_id IS NULL
		`, reservation.ID, run.ID, run.FencingToken)
		if result.Error != nil {
			return nil, fmt.Errorf("bind the sweep reservation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return nil, ErrSweepConflict
		}
		return reservation, nil
	}

	reservation, err := bitcoinutxo.LoadTx(tx, *run.ReservationID)
	if err != nil {
		return nil, err
	}
	// Re-price the same coins at the current rate: the fee may change, the coins may not.
	priced, err := bitcoinutxo.Consolidate(
		reservation.Coins, treasuryScript, feeRateSatPerVByte, policy.MinimumSweepSat)
	if err != nil {
		return nil, err
	}
	if priced.InputSat != reservation.ReservedSat {
		return nil, fmt.Errorf(
			"%w: reservation %s holds %d sat but its coins sum to %d",
			ErrSigningFailed, reservation.ID, reservation.ReservedSat, priced.InputSat)
	}
	reservation.FeeSat = priced.FeeSat
	return reservation, nil
}

type SweepRelease bool

const (
	SweepAttempted SweepRelease = true
	SweepWaited    SweepRelease = false
)

// A waited cycle gets its attempt back: ClaimSweep charges one up front. Only a run holding no coins returns to the queue.
func (s *Store) ReleaseSweepClaim(
	ctx context.Context, run SweepRun, retryDelay time.Duration,
	code string, release SweepRelease,
) error {
	if s == nil || s.db == nil || ctx == nil || run.ID == uuid.Nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	// GREATEST keeps attempt_count >= 0; the lease CHECK's > 0 arm binds only in `signing`, which this row leaves.
	attempts := "attempt_count"
	if release == SweepWaited {
		attempts = "GREATEST(attempt_count - 1, 0)"
	}
	// Detached: a cycle its deadline cut must not leave the run to wait out its lease.
	ctx, cancel := outbound.RecordContext(ctx)
	defer cancel()
	result := s.db.WithContext(ctx).Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       attempt_count = `+attempts+`,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		   AND reservation_id IS NULL
	`, retryDelay.Microseconds(), run.ID, run.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("release the Bitcoin sweep claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepConflict
	}
	return nil
}
