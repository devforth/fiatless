package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury pays every fee, so a payout that leaves it rent-paying fails even when it moves only tokens.
var ErrTreasuryRentFloor = errors.New("Solana treasury would fall below its rent-exempt minimum")

// Short of the mint, the transfer is included and fails: the fee burns for nothing.
var ErrTreasuryTokensShort = errors.New("Solana treasury token account cannot fund the payout")

const (
	treasuryHeldBackCode = "treasury_rent_exempt_minimum_insufficient"
	fundsHeldBackCode    = "treasury_funds_insufficient"
)

// The treasury signs every consolidation as fee payer, two signatures, so a payout leaves the next one's fee too.
func keptForConsolidation(feeLamports int64) int64 { return 2 * feeLamports }

// Why the treasury cannot fund a payout, NULL if it can: its SOL above the floor, then its tokens of the mint.
func heldBackReason(treasury TreasuryBalance, feeLamports int64) string {
	return fmt.Sprintf(`(
	SELECT CASE
	         WHEN %d::numeric - %d - %d - %d
	              - CASE WHEN asset.standard = 'native' THEN 1000000000 * candidate.amount ELSE %d END
	              - 1000000000 * COALESCE((
	                    SELECT sum(hold.amount)
	                      FROM withdrawal_reservations AS hold
	                      JOIN chain_assets AS sol
	                        ON sol.id = hold.chain_asset_id AND sol.standard = 'native'
	                     WHERE hold.blockchain_id = candidate.blockchain_id
	                       AND hold.status = 'active'
	                       AND hold.withdrawal_id <> candidate.id), 0)
	              -- the treasury pays the fee of every consolidation, and the first SPL sweep of a mint its token account
	              - 1000000000 * COALESCE((
	                    SELECT sum(sweep.amount)
	                      FROM evm_sweep_fee_reservations AS sweep
	                     WHERE sweep.blockchain_id = candidate.blockchain_id
	                       AND sweep.status = 'active'), 0)
	              < 0
	         THEN 'treasury_rent_exempt_minimum_insufficient'
	         WHEN %s THEN 'node_not_ready'
	         WHEN asset.standard = 'solana_spl'
	              AND COALESCE(%s, 0) / power(10::numeric, asset.decimals) - COALESCE((
	                    SELECT sum(hold.amount)
	                      FROM withdrawal_reservations AS hold
	                     WHERE hold.chain_asset_id = asset.id
	                       AND hold.purpose = 'principal'
	                       AND hold.status = 'active'
	                       AND hold.withdrawal_id <> candidate.id), 0)
	              < candidate.amount
	         THEN 'treasury_funds_insufficient'
	       END
	  FROM chain_assets AS asset
	 WHERE asset.id = candidate.chain_asset_id)`,
		treasury.Lamports, treasury.RentExemptLamports, keptForConsolidation(feeLamports), feeLamports,
		treasury.TokenAccountRentLamports, candidateAssetIn(treasury.Unread), tokenAtomic(treasury.Tokens))
}

// Whether the candidate's asset is one of these; C-21: an unread mint holds back only its own withdrawals.
func candidateAssetIn(assets []uuid.UUID) string {
	if len(assets) == 0 {
		return "false"
	}
	quoted := make([]string, 0, len(assets))
	for _, assetID := range assets {
		quoted = append(quoted, "'"+assetID.String()+"'::uuid")
	}
	return "candidate.chain_asset_id IN (" + strings.Join(quoted, ", ") + ")"
}

// UUIDs and integers only: nothing formatted here is input.
func tokenAtomic(tokens map[uuid.UUID]uint64) string {
	if len(tokens) == 0 {
		return "NULL::numeric"
	}
	var sql strings.Builder
	sql.WriteString("CASE asset.id")
	for assetID, atomic := range tokens {
		fmt.Fprintf(&sql, " WHEN '%s'::uuid THEN %d::numeric", assetID, atomic)
	}
	sql.WriteString(" END")
	return sql.String()
}

// Held back only while the ledger would reserve it: one the ledger cannot cover is claimed and fails by name.
func heldBackFor(treasury TreasuryBalance, feeLamports int64) string {
	return `(` + heldBackReason(treasury, feeLamports) + ` IS NOT NULL AND ` +
		outbound.LedgerCovers(big.NewInt(feeLamports)) + `)`
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund must wait unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	treasury TreasuryBalance, feeLamports int64,
) (*Execution, error) {
	if feeLamports <= 0 {
		return nil, ErrInvalidStore
	}
	return s.claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{
		ParkUnloadable: true,
		CandidateFilter: `
			          AND NOT ` + heldBackFor(treasury, feeLamports),
	})
}

// The fence under the native account lock every Solana signing takes; the gate can race a replica.
func checkTreasuryFloor(
	tx *gorm.DB, lease Lease, treasury TreasuryBalance, feeLamports int64,
) error {
	var reason *string
	if err := tx.Raw(`SELECT `+heldBackReason(treasury, feeLamports)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		lease.WithdrawalID).Row().Scan(&reason); err != nil {
		return fmt.Errorf("check the Solana treasury's rent-exempt minimum: %w", err)
	}
	switch {
	case reason == nil:
		return nil
	case *reason == fundsHeldBackCode:
		return fmt.Errorf("%w: its balance net of other payouts is short of this one", ErrTreasuryTokensShort)
	default:
		return fmt.Errorf("%w: %d lamports cannot fund this payout and keep a consolidation's %d-lamport fee "+
			"above the %d-lamport minimum", ErrTreasuryRentFloor, treasury.Lamports,
			keptForConsolidation(feeLamports), treasury.RentExemptLamports)
	}
}

// Names why a payout waits: an unclaimed row records nothing on its own.
func (s *Store) markHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, treasury TreasuryBalance, feeLamports int64,
) error {
	return s.markWaiting(ctx, networkIDs, heldBackReason(treasury, feeLamports),
		outbound.ClaimedKinds("candidate", false)+` AND `+outbound.LedgerCovers(big.NewInt(feeLamports)))
}

// reason and filter are SQL over alias candidate, built from integers and UUIDs only.
func (s *Store) markWaiting(ctx context.Context, networkIDs []uuid.UUID, reason, filter string) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS target
		   SET last_error = held.reason, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM (SELECT candidate.id, `+reason+` AS reason
		          FROM withdrawals AS candidate
		         WHERE candidate.blockchain_id IN ? AND candidate.status = 'queued'`+filter+`) AS held
		 WHERE target.id = held.id AND held.reason IS NOT NULL
		   AND target.last_error IS DISTINCT FROM held.reason`, networkIDs).Error; err != nil {
		return fmt.Errorf("record the Solana withdrawals waiting on the treasury: %w", err)
	}
	return nil
}

// Lets an idle cycle skip the node entirely; each instance asks only of the kinds it claims.
func (s *Store) hasDueWithdrawal(ctx context.Context, networkIDs []uuid.UUID, sweeps bool) (bool, error) {
	var due bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		    SELECT 1 FROM withdrawals AS withdrawal
		     WHERE withdrawal.blockchain_id IN ? AND withdrawal.status = 'queued'
		       AND (withdrawal.next_attempt_at IS NULL OR withdrawal.next_attempt_at <= clock_timestamp())
		       AND withdrawal.attempt_count < withdrawal.max_attempts`+outbound.ClaimedKinds("withdrawal", sweeps)+`)
	`, networkIDs).Row().Scan(&due); err != nil {
		return false, fmt.Errorf("look for a due Solana withdrawal: %w", err)
	}
	return due, nil
}

type dueSPLAsset struct {
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	Mint         string    `gorm:"column:mint"`
}

func (s *Store) dueSPLAssets(ctx context.Context, networkIDs []uuid.UUID, sweeps bool) ([]dueSPLAsset, error) {
	var assets []dueSPLAsset
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT asset.id AS chain_asset_id, asset.identity ->> 'mint' AS mint
		  FROM withdrawals AS withdrawal
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id AND asset.standard = 'solana_spl'
		 WHERE withdrawal.blockchain_id IN ? AND withdrawal.status = 'queued'
		   AND (withdrawal.next_attempt_at IS NULL OR withdrawal.next_attempt_at <= clock_timestamp())
		   AND withdrawal.attempt_count < withdrawal.max_attempts`+outbound.ClaimedKinds("withdrawal", sweeps)+`
		   AND asset.identity ->> 'mint' IS NOT NULL
	`, networkIDs).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("list the Solana token withdrawals that are due: %w", err)
	}
	return assets, nil
}

// A data-less account's rent-exempt minimum on mainnet; devnet charged 650,240 on 2026-11-17 (SOL-24).
const RentExemptMinimumLamports = 890_880

// What a 165-byte token account's rent cost on mainnet; the figure takes the node's own answer once it has one.
const tokenAccountRentLamports = 2_039_280

// The rent-exempt minimums the node last answered, read with the treasury before every claim.
type rentMinimums struct{ account, tokenAccount uint64 }

// A token payout may also pay to create the destination's token account.
func (w *Worker) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	if w == nil {
		return nil
	}
	rent := rentMinimums{account: RentExemptMinimumLamports, tokenAccount: tokenAccountRentLamports}
	if read := w.rent.Load(); read != nil {
		rent = *read
	}
	fee := big.NewInt(w.config.FeeLamports)
	ceiling := treasurycustody.PayoutCeiling{
		Fee: fee, TokenFee: new(big.Int).Add(fee, new(big.Int).SetUint64(rent.tokenAccount)), LedgerFee: fee,
		Floor: new(big.Int).Add(new(big.Int).SetUint64(rent.account),
			big.NewInt(keptForConsolidation(w.config.FeeLamports))),
	}
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling, len(w.config.NetworkIDs))
	for _, networkID := range w.config.NetworkIDs {
		ceilings[networkID] = ceiling
	}
	return ceilings
}
