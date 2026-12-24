package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signing past the reserve is included as tecUNFUNDED_PAYMENT: the fee burns and the payout fails for good.
const reserveHeldBackCode = "treasury_reserve_insufficient"

var ErrReserveUnmet = errors.New("XRPL account cannot fund the transaction above its reserve")

// Why the treasury cannot fund a payout, NULL if it can: its XRP above the reserve, none while no reading holds it.
const heldBackReason = `(
	SELECT CASE
	         WHEN %[2]t OR COALESCE(xrpl_account_spendable_drops(candidate.blockchain_id, treasury.main_address), 0)
	              - 1000000 * %[3]s
	              < 1000000 * candidate.amount + %[1]d
	         THEN 'treasury_reserve_insufficient'
	       END
	  FROM chain_signer_bindings AS treasury
	 WHERE treasury.blockchain_id = candidate.blockchain_id)`

type ReserveObservation struct {
	BlockchainID   uuid.UUID
	Address        string
	BalanceDrops   int64
	OwnerCount     int64
	BaseDrops      int64
	IncrementDrops int64
	ObservedLedger uint32
}

func (s *Store) RecordReserve(ctx context.Context, observation ReserveObservation) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidStore
	}
	if observation.BlockchainID == uuid.Nil || observation.Address == "" ||
		observation.ObservedLedger == 0 || observation.BaseDrops <= 0 ||
		observation.IncrementDrops <= 0 {
		return fmt.Errorf("%w: incomplete XRPL reserve observation", ErrInvalidStore)
	}
	result := s.db.WithContext(ctx).Exec(`
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, clock_timestamp())
		ON CONFLICT (blockchain_id, account_address) DO UPDATE
		   SET xrp_balance_drops = EXCLUDED.xrp_balance_drops,
		       owner_count = EXCLUDED.owner_count,
		       reserve_base_drops = EXCLUDED.reserve_base_drops,
		       reserve_increment_drops = EXCLUDED.reserve_increment_drops,
		       observed_ledger = EXCLUDED.observed_ledger,
		       observed_at = EXCLUDED.observed_at
		 WHERE EXCLUDED.observed_ledger >= xrpl_account_reserves.observed_ledger
	`, observation.BlockchainID, observation.Address, observation.BalanceDrops,
		observation.OwnerCount, observation.BaseDrops, observation.IncrementDrops,
		int64(observation.ObservedLedger))
	if result.Error != nil {
		return fmt.Errorf("record the XRPL account reserve: %w", result.Error)
	}
	return nil
}

// A rejected send requeues with its holds; provably absent, they never spend.
const spendingHolder = `NOT (holder.status = 'queued' AND
	                     xrpl_signed_send_is_provably_absent(holder.id, holder.blockchain_id))`

// A sweep's fee is its deposit address's to pay.
var xrpHolds = outbound.Holds{
	From:  "withdrawal_reservations AS hold JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id",
	Where: "hold.status = 'active' AND holder.source_address IS NULL AND " + spendingHolder,
	Key:   "hold.blockchain_id", Mine: "hold.withdrawal_id = candidate.id",
}

// feeDrops is validated configuration, never input.
func heldBackReasonFor(feeDrops int64, unfunded bool) string {
	return fmt.Sprintf(heldBackReason, feeDrops, unfunded,
		xrpHolds.HeldByOthers("candidate.blockchain_id"))
}

// Held back only while the ledger would reserve it: one the ledger cannot cover is claimed and fails by name.
func heldBackFor(feeDrops int64, unfunded bool) string {
	return `(` + heldBackReasonFor(feeDrops, unfunded) + ` IS NOT NULL AND ` +
		outbound.LedgerCovers(big.NewInt(feeDrops)) + `)`
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund must wait unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	feeDrops int64, unfunded bool,
) (*Execution, error) {
	if feeDrops <= 0 {
		return nil, ErrInvalidStore
	}
	return s.claim(ctx, owner, networkIDs, leaseDuration, unparked("candidate")+`
			          AND NOT `+heldBackFor(feeDrops, unfunded))
}

// The fence under the sequence lock; the gate can race another replica's signing.
func checkReserve(tx *gorm.DB, execution Execution, feeDrops int64) error {
	var reason *string
	if err := tx.Raw(`SELECT `+heldBackReasonFor(feeDrops, false)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		execution.Lease.WithdrawalID).Row().Scan(&reason); err != nil {
		return fmt.Errorf("check the XRPL treasury reserve: %w", err)
	}
	if reason == nil {
		return nil
	}
	return fmt.Errorf("%w: %s cannot fund this payout and a %d-drop fee above its reserve",
		ErrReserveUnmet, execution.SourceAddress, feeDrops)
}

// A due payout's wait while the node's fee floor is above the payout fee, as Bitcoin's node floor names it.
const feeFloorHeldBackCode = "fee_below_node_floor"

// Names an unclaimed wait on every due withdrawal of this instance's kinds; a spent one keeps why its last attempt ended.
func (s *Store) markWaiting(ctx context.Context, networkIDs []uuid.UUID, code string) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS waiting
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id IN ? AND `+outbound.Due("waiting")+`
		   AND last_error IS DISTINCT FROM ?`+s.ownKinds("waiting")+unparked("waiting"),
		code, networkIDs, code).Error; err != nil {
		return fmt.Errorf("record the XRPL withdrawals waiting as %s: %w", code, err)
	}
	return nil
}

// Names why a payout waits: an unclaimed row records nothing on its own.
func (s *Store) markHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, feeDrops int64, unfunded bool,
) error {
	return s.markHeld(ctx, networkIDs, heldBackReasonFor(feeDrops, unfunded),
		` AND `+outbound.LedgerCovers(big.NewInt(feeDrops)))
}

// Names why each queued withdrawal of this instance's kinds waits unclaimed; reason (NULL where it does not wait) and
// filter are SQL over alias candidate, constants and integers only.
func (s *Store) markHeld(ctx context.Context, networkIDs []uuid.UUID, reason, filter string) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS target
		   SET last_error = held.reason, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM (SELECT candidate.id, `+reason+` AS reason
		          FROM withdrawals AS candidate
		         WHERE candidate.blockchain_id IN ? AND candidate.status = 'queued'`+
		filter+s.ownKinds("candidate")+unparked("candidate")+`) AS held
		 WHERE target.id = held.id AND held.reason IS NOT NULL
		   AND target.last_error IS DISTINCT FROM held.reason`, networkIDs).Error; err != nil {
		return fmt.Errorf("record the XRPL withdrawals that wait: %w", err)
	}
	return nil
}

// A due payout needs this cycle's balance; otherwise only a reading missing or older than ten minutes does.
func (s *Store) needsTreasuryRead(
	ctx context.Context, networkIDs []uuid.UUID, treasury string, payouts bool,
) (bool, error) {
	var needed bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT (? AND EXISTS (
		           SELECT 1 FROM withdrawals AS due
		            WHERE blockchain_id IN ? AND `+outbound.Due("due")+s.ownKinds("due")+unparked("due")+`))
		    OR (SELECT count(*) FROM xrpl_account_reserves
		         WHERE blockchain_id IN ? AND account_address = ?
		           AND observed_at > clock_timestamp() - interval '10 minutes') < ?
	`, payouts, networkIDs, networkIDs, treasury, len(networkIDs)).Row().Scan(&needed); err != nil {
		return false, fmt.Errorf("decide whether the XRPL treasury needs the node: %w", err)
	}
	return needed, nil
}

// The fee every payout holds; the reserve is read from the treasury's own reading, not configured.
func (w *Worker) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	if w == nil {
		return nil
	}
	fee := big.NewInt(w.config.FeeDrops)
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling, len(w.config.NetworkIDs))
	for _, networkID := range w.config.NetworkIDs {
		ceilings[networkID] = treasurycustody.PayoutCeiling{Fee: fee, TokenFee: fee, LedgerFee: fee}
	}
	return ceilings
}
