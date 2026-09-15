package bitcoinoutbound

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinutxo"
)

// The consolidation sweep gathers deposit-address coins into the treasury,
// which is all withdrawals spend: without it every payout reports insufficient
// funds. It lives here because it shares the signer, node, fee source and
// safety argument with the withdrawal lane.

var (
	ErrNoSweepWork      = errors.New("no Bitcoin consolidation is ready")
	ErrSweepConflict    = errors.New("Bitcoin sweep state changed underneath the worker")
	ErrSweepNotSettled  = errors.New("no Bitcoin consolidation is ready to settle")
	ErrInvalidSweepPlan = errors.New("invalid Bitcoin consolidation plan")
)

// SweepRun is one claimed consolidation.
type SweepRun struct {
	ID              uuid.UUID
	ProjectID       uuid.UUID
	BlockchainID    uuid.UUID
	ChainAssetID    uuid.UUID
	TreasuryAddress string
	Owner           string
	FencingToken    int64
	ReservationID   *uuid.UUID
}

// PreparedSweep is a signed consolidation, ready to broadcast.
type PreparedSweep struct {
	RunID         uuid.UUID
	IntentID      uuid.UUID
	ReservationID uuid.UUID
	// AttemptID and AttemptToken are the fenced send record, opened before the
	// bytes reach a node; the token is what makes recording an outcome exclusive.
	AttemptID    uuid.UUID
	AttemptToken uuid.UUID
	TxID         string
	InputSat     int64
	TreasurySat  int64
	FeeSat       int64
	signedBytes  []byte
}

// SignedBytes are the exact bytes to broadcast; a rebroadcast resends them unchanged.
func (p PreparedSweep) SignedBytes() []byte { return p.signedBytes }

// SweepPolicy bounds what a consolidation will do.
type SweepPolicy struct {
	// MinimumSweepSat is what must reach the treasury for a sweep to be worth its fee.
	MinimumSweepSat int64
	// CoinLeaseDuration is how long the coin hold survives without progress.
	CoinLeaseDuration time.Duration
	// ProviderID names the node the send is offered to, recorded on the attempt.
	ProviderID string
}

// OpenSweep creates a queued run when none is in flight; ErrNoSweepWork
// otherwise (uq_bitcoin_sweep_runs_in_flight permits one per network).
func (s *Store) OpenSweep(
	ctx context.Context, network SweepNetwork, owner string,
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
		projectID, err := sweepProject(tx, network)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			INSERT INTO bitcoin_sweep_runs (
				id, project_id, blockchain_id, chain_asset_id, status,
				treasury_address, next_attempt_at, created_by)
			VALUES (?, ?, ?, ?, 'queued', ?, clock_timestamp(), ?)
			ON CONFLICT DO NOTHING
		`, runID, projectID, network.BlockchainID, network.ChainAssetID,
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

// sweepProject reads which project owns the deposit coins waiting to be swept;
// the treasury is excluded, and no coins is ErrNothingToConsolidate.
func sweepProject(tx *gorm.DB, network SweepNetwork) (uuid.UUID, error) {
	var projects []uuid.UUID
	if err := tx.Raw(`
		SELECT DISTINCT deposit.project_id
		  FROM bitcoin_utxos AS coin
		  JOIN wallets AS wallet
		    ON wallet.address = coin.address
		  JOIN deposit_wallets AS deposit
		    ON deposit.wallet_id = wallet.id
		   AND deposit.blockchain_id = coin.blockchain_id
		   AND deposit.status = 'active'
		 WHERE coin.blockchain_id = ?
		   AND coin.status = 'available'
		   AND coin.address <> ?
	`, network.BlockchainID, network.TreasuryAddress).Scan(&projects).Error; err != nil {
		return uuid.Nil, fmt.Errorf("resolve the Bitcoin sweep project: %w", err)
	}
	switch len(projects) {
	case 0:
		return uuid.Nil, bitcoinutxo.ErrNothingToConsolidate
	case 1:
		return projects[0], nil
	default:
		return uuid.Nil, fmt.Errorf("%w (%d projects)", ErrSweepSpansProjects, len(projects))
	}
}

// SweepNetwork is the network a consolidation runs on. It carries no project:
// the project is derived from the swept deposit wallets, never configured.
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

// ErrSweepSpansProjects means the available deposit coins belong to more than
// one project; the treasury output credits exactly one, so the lane stops.
var ErrSweepSpansProjects = errors.New(
	"Bitcoin consolidation: the available deposit coins belong to more than one project")

// ClaimSweep takes the next runnable consolidation under a fenced lease.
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
			ProjectID       uuid.UUID  `gorm:"column:project_id"`
			BlockchainID    uuid.UUID  `gorm:"column:blockchain_id"`
			ChainAssetID    uuid.UUID  `gorm:"column:chain_asset_id"`
			TreasuryAddress string     `gorm:"column:treasury_address"`
			Fence           int64      `gorm:"column:lease_fencing_token"`
			ReservationID   *uuid.UUID `gorm:"column:reservation_id"`
		}
		// Claimable when queued, or when signing under a lapsed lease (a worker
		// that died mid-cycle; the retry re-signs the same reserved outpoints).
		result := tx.Raw(`
			UPDATE bitcoin_sweep_runs AS target
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ?),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			  FROM (
			      SELECT candidate.id
			        FROM bitcoin_sweep_runs AS candidate
			       WHERE candidate.blockchain_id IN ?
			         AND candidate.attempt_count < candidate.max_attempts
			         AND (
			             (candidate.status = 'queued' AND
			              (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp()))
			             OR
			             (candidate.status = 'signing' AND
			              candidate.lease_expires_at <= clock_timestamp())
			         )
			       ORDER BY candidate.created_at
			       LIMIT 1
			         FOR UPDATE SKIP LOCKED
			  ) AS picked
			 WHERE target.id = picked.id
			 RETURNING target.id, target.project_id, target.blockchain_id,
			           target.chain_asset_id, target.treasury_address,
			           target.lease_fencing_token, target.reservation_id
		`, owner, leaseDuration.Seconds(), networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim a Bitcoin consolidation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNoSweepWork
		}
		run = &SweepRun{
			ID: claimed.ID, ProjectID: claimed.ProjectID,
			BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			TreasuryAddress: claimed.TreasuryAddress, Owner: owner,
			FencingToken: claimed.Fence, ReservationID: claimed.ReservationID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

// PrepareSweep reserves the deposit coins, signs one transaction over exactly
// them, and records the intent. An existing reservation is reused: a retry
// must spend the same outpoints.
func (s *Store) PrepareSweep(
	ctx context.Context, run SweepRun, signer *TreasurySigner,
	feeRateSatPerVByte int64, policy SweepPolicy,
) (PreparedSweep, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
		return PreparedSweep{}, ErrInvalidStore
	}
	if feeRateSatPerVByte <= 0 || policy.CoinLeaseDuration <= 0 {
		return PreparedSweep{}, fmt.Errorf(
			"%w: a positive fee rate and coin lease are required", ErrInvalidSweepPlan)
	}
	if strings.TrimSpace(policy.ProviderID) == "" {
		return PreparedSweep{}, fmt.Errorf(
			"%w: a provider is required to open a send attempt", ErrInvalidSweepPlan)
	}
	// The signer's treasury and the run's are derived independently; they must agree.
	if signer.TreasuryAddress() != run.TreasuryAddress {
		return PreparedSweep{}, fmt.Errorf(
			"%w: the signer holds %s but the run sweeps to %s",
			ErrInvalidSweepPlan, signer.TreasuryAddress(), run.TreasuryAddress)
	}
	treasuryScript, err := signer.ScriptFor(run.TreasuryAddress)
	if err != nil {
		return PreparedSweep{}, fmt.Errorf("%w: %v", ErrInvalidSweepPlan, err)
	}

	var prepared PreparedSweep
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		reservation, err := s.sweepReservation(
			tx, run, treasuryScript, feeRateSatPerVByte, policy)
		if err != nil {
			return err
		}

		signed, err := signer.SignReserved(SigningPlan{
			Coins:           reservation.Coins,
			RecipientScript: treasuryScript,
			RecipientSat:    reservation.ReservedSat - reservation.FeeSat,
			// No change output: change would leave coins on a deposit address.
			ChangeScript: nil, ChangeSat: 0,
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		// Catches a signer that dropped, added or altered an output; the rate and
		// size are ck_bitcoin_sweep_intents_relay_floor's.
		if signed.FeeSat != reservation.FeeSat {
			return fmt.Errorf(
				"%w: signer computed a %d sat fee but the reservation holds %d",
				ErrSigningFailed, signed.FeeSat, reservation.FeeSat)
		}

		// The exact bytes and the attempt go in before the send: once the
		// transaction confirms, validate_new_bitcoin_sweep_intent refuses a
		// re-signing, so re-sending these bytes is the only recovery.
		// ck_bitcoin_sweep_intents_exact_bytes ties the digest to them.
		intentID := uuid.New()
		digest := sha256.Sum256(signed.Wire)
		if err := tx.Exec(`
			INSERT INTO bitcoin_sweep_intents (
				id, run_id, project_id, blockchain_id, reservation_id, txid,
				input_count, input_total_sat, treasury_sat, fee_sat,
				treasury_script, fee_rate_sat_per_vbyte, estimated_vsize,
				signed_transaction_bytes, signed_transaction_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, intentID, run.ID, run.ProjectID, run.BlockchainID, reservation.ID,
			signed.TxID, len(reservation.Coins), reservation.ReservedSat,
			reservation.ReservedSat-reservation.FeeSat, reservation.FeeSat,
			treasuryScript, feeRateSatPerVByte, signed.VSize,
			signed.Wire, digest[:]).Error; err != nil {
			return fmt.Errorf("record the Bitcoin sweep intent: %w", err)
		}

		prepared = PreparedSweep{
			RunID: run.ID, IntentID: intentID, ReservationID: reservation.ID,
			AttemptID: uuid.New(), AttemptToken: uuid.New(),
			TxID: signed.TxID, InputSat: reservation.ReservedSat,
			TreasurySat: reservation.ReservedSat - reservation.FeeSat,
			FeeSat:      reservation.FeeSat, signedBytes: signed.Wire,
		}
		if err := tx.Exec(`
			INSERT INTO bitcoin_sweep_broadcast_attempts (
				id, run_id, sweep_intent_id, blockchain_id, attempt_token,
				run_fencing_token, provider, worker_id, status, started_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'started', clock_timestamp())
		`, prepared.AttemptID, run.ID, intentID, run.BlockchainID,
			prepared.AttemptToken, run.FencingToken, policy.ProviderID,
			run.Owner).Error; err != nil {
			return fmt.Errorf("open the Bitcoin sweep send attempt: %w", err)
		}
		return nil
	})
	if err != nil {
		return PreparedSweep{}, err
	}
	return prepared, nil
}

// sweepReservation returns the run's existing coin hold, re-priced, or takes a
// new one.
func (s *Store) sweepReservation(
	tx *gorm.DB, run SweepRun, treasuryScript []byte,
	feeRateSatPerVByte int64, policy SweepPolicy,
) (*bitcoinutxo.Reservation, error) {
	if run.ReservationID == nil {
		reservation, err := bitcoinutxo.ReserveConsolidationTx(
			tx, bitcoinutxo.ConsolidationRequest{
				BlockchainID: run.BlockchainID, ProjectID: run.ProjectID,
				TreasuryScript: treasuryScript, TreasuryAddress: run.TreasuryAddress,
				FeeRateSatPerVByte: feeRateSatPerVByte,
				MinimumSweepSat:    policy.MinimumSweepSat,
				Owner:              run.Owner, LeaseDuration: policy.CoinLeaseDuration,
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

// SweepRelease says whether the released cycle spent one of the run's attempts.
type SweepRelease bool

const (
	// SweepAttempted is a cycle that tried and failed; it spends an attempt.
	SweepAttempted SweepRelease = true
	// SweepWaited is a cycle that declined to act; it spends nothing.
	SweepWaited SweepRelease = false
)

// ReleaseSweepClaim returns a run to the queue after a cycle that never
// reserved anything. A waited cycle gives its attempt back: ClaimSweep charges
// one before the cycle knows its kind, and the lane is meant to decline while
// deposits are not worth moving; twenty charged waits retire the run inside
// uq_bitcoin_sweep_runs_in_flight forever, and every payout then fails for
// insufficient funds. A run holding coins is not covered
// (ck_bitcoin_sweep_runs_reservation_by_status); it waits out its lease.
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
	// GREATEST guards `attempt_count >= 0`; ck_bitcoin_sweep_runs_lease's `> 0`
	// arm binds only while status = 'signing', which this row is leaving.
	attempts := "attempt_count"
	if release == SweepWaited {
		attempts = "GREATEST(attempt_count - 1, 0)"
	}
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
