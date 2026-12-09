package xrploutbound

import (
	"context"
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

// An issued amount beyond the treasury's own line is included as tecPATH_PARTIAL: the fee burns for nothing.
const fundsHeldBackCode = "treasury_funds_insufficient"

// Why the treasury cannot fund a payout, NULL if it can: its XRP above the reserve, then its own line of the currency.
const heldBackReason = `(
	SELECT CASE
	         WHEN %[2]t OR xrpl_account_spendable_drops(candidate.blockchain_id, treasury.main_address)
	              - 1000000 * COALESCE((
	                    SELECT sum(hold.amount)
	                      FROM withdrawal_reservations AS hold
	                      JOIN chain_assets AS xrp
	                        ON xrp.id = hold.chain_asset_id AND xrp.standard = 'native'
	                      JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id
	                     WHERE hold.blockchain_id = candidate.blockchain_id
	                       AND hold.status = 'active'
	                       AND hold.withdrawal_id <> candidate.id
	                       -- a sweep's fee is its deposit address's to pay
	                       AND holder.source_address IS NULL
	                       -- a rejected send requeues with its holds; provably absent, they never spend
	                       AND NOT (holder.status = 'queued' AND
	                                xrpl_signed_send_is_provably_absent(holder.id, holder.blockchain_id))), 0)
	              < CASE WHEN asset.standard = 'native' THEN 1000000 * candidate.amount ELSE 0 END + %[1]d
	         THEN 'treasury_reserve_insufficient'
	         WHEN asset.standard = 'xrpl_issued'
	              AND treasury.main_address <> asset.identity ->> 'issuer'
	              -- A line refused for more than its balance, such as the issuer's freeze, is no wait: the claim fails it.
	              AND COALESCE(xrpl_trust_line_refusal(candidate.blockchain_id, treasury.main_address, asset.id,
	                                                   candidate.amount, 'send'), '')
	                  IN ('', 'trust_line_balance_is_insufficient', 'trust_line_is_not_provisioned')
	              AND COALESCE(line.balance, 0) - COALESCE((
	                    SELECT sum(hold.amount)
	                      FROM withdrawal_reservations AS hold
	                      JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id
	                     WHERE hold.chain_asset_id = asset.id
	                       AND hold.purpose = 'principal'
	                       AND hold.status = 'active'
	                       AND hold.withdrawal_id <> candidate.id
	                       AND NOT (holder.status = 'queued' AND
	                                xrpl_signed_send_is_provably_absent(holder.id, holder.blockchain_id))), 0)
	              < candidate.amount
	         THEN 'treasury_funds_insufficient'
	       END
	  FROM chain_assets AS asset
	  JOIN chain_signer_bindings AS treasury ON treasury.blockchain_id = candidate.blockchain_id
	  LEFT JOIN xrpl_trust_lines AS line
	    ON line.blockchain_id = candidate.blockchain_id
	   AND line.account_address = treasury.main_address
	   AND line.chain_asset_id = asset.id
	 WHERE asset.id = candidate.chain_asset_id)`

// feeDrops is validated configuration, never input.
func heldBackReasonFor(feeDrops int64, unfunded bool) string {
	return fmt.Sprintf(heldBackReason, feeDrops, unfunded)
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
	switch {
	case reason == nil:
		return nil
	case *reason == fundsHeldBackCode:
		return fmt.Errorf("%w: %s cannot pay this amount net of other payouts",
			ErrIssuedFundsUnmet, execution.SourceAddress)
	default:
		return fmt.Errorf("%w: %s cannot fund this payout and a %d-drop fee above its reserve",
			ErrReserveUnmet, execution.SourceAddress, feeDrops)
	}
}

// A due payout's wait while the node's fee floor is above the payout fee, as Bitcoin's node floor names it.
const feeFloorHeldBackCode = "fee_below_node_floor"

// Names an unclaimed wait on every due withdrawal of this instance's kinds.
func (s *Store) markWaiting(ctx context.Context, networkIDs []uuid.UUID, code string) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS waiting
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id IN ? AND status = 'queued'
		   AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())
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
		            WHERE blockchain_id IN ? AND status = 'queued'
		              AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())
		              AND attempt_count < max_attempts`+s.ownKinds("due")+unparked("due")+`))
		    OR (SELECT count(*) FROM xrpl_account_reserves
		         WHERE blockchain_id IN ? AND account_address = ?
		           AND observed_at > clock_timestamp() - interval '10 minutes') < ?
	`, payouts, networkIDs, networkIDs, treasury, len(networkIDs)).Row().Scan(&needed); err != nil {
		return false, fmt.Errorf("decide whether the XRPL treasury needs the node: %w", err)
	}
	return needed, nil
}

type dueIssuedAsset struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	Currency     string    `gorm:"column:currency"`
	Issuer       string    `gorm:"column:issuer"`
}

func (s *Store) dueIssuedAssets(ctx context.Context, networkIDs []uuid.UUID) ([]dueIssuedAsset, error) {
	var assets []dueIssuedAsset
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT withdrawal.blockchain_id, asset.id AS chain_asset_id,
		       asset.identity ->> 'currency' AS currency, asset.identity ->> 'issuer' AS issuer
		  FROM withdrawals AS withdrawal
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id AND asset.standard = 'xrpl_issued'
		 WHERE withdrawal.blockchain_id IN ? AND withdrawal.status = 'queued'
		   AND (withdrawal.next_attempt_at IS NULL OR withdrawal.next_attempt_at <= clock_timestamp())
		   AND withdrawal.attempt_count < withdrawal.max_attempts
		   AND asset.identity ->> 'currency' IS NOT NULL
		   AND asset.identity ->> 'issuer' IS NOT NULL`+unparked("withdrawal"), networkIDs).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("list the XRPL issued payouts that are due: %w", err)
	}
	return assets, nil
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
