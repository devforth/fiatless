package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signing past the treasury's balance is refused or reverts on chain and burns the fee.
const treasuryHeldBackCode = "treasury_funds_insufficient"

var ErrTreasuryUnderfunded = errors.New("the Tron treasury cannot fund this payout")

// The worker's pre-claim read of the treasury, atomic units by chain asset.
type TreasuryReading struct {
	Balances map[uuid.UUID]*big.Int
}

// The ledger covers it (the reservation's own check) but the treasury, net of in-flight holds, cannot.
// Unread cannot fund; the held fee covers what either kind of payout can burn.
func treasuryHeldBack(reading TreasuryReading, maximumFeeSun *big.Int) string {
	fee := new(big.Int).Set(maximumFeeSun)
	return fmt.Sprintf(`EXISTS (
	SELECT 1
	  FROM chain_assets AS asset
	  JOIN chain_assets AS native
	    ON native.blockchain_id = candidate.blockchain_id AND native.standard = 'native'
	  LEFT JOIN (VALUES %[1]s) AS funds(chain_asset_id, atomic) ON funds.chain_asset_id = asset.id
	  LEFT JOIN (VALUES %[1]s) AS gas(chain_asset_id, atomic) ON gas.chain_asset_id = native.id
	 WHERE asset.id = candidate.chain_asset_id
	   AND %[2]s
	   AND NOT COALESCE(
	       gas.atomic - %[4]s - COALESCE((
	           SELECT sum(sweep.amount) FROM evm_sweep_fee_reservations AS sweep
	            WHERE sweep.blockchain_id = candidate.blockchain_id AND sweep.status = 'active'), 0)
	           * power(10::numeric, native.decimals)
	       >= CASE WHEN asset.id = native.id
	               THEN %[3]s + candidate.amount * power(10::numeric, asset.decimals)
	               ELSE %[3]s END
	       AND (asset.id = native.id OR
	            funds.atomic - %[5]s >= candidate.amount * power(10::numeric, asset.decimals)),
	       FALSE))`,
		treasuryValues(reading), outbound.LedgerCovers(fee),
		fee.String(), othersHeld("native"), othersHeld("asset"))
}

// Other in-flight holds the treasury pays, atomic: the balance still shows money they will spend. A sweep's are its
// deposit address's.
func othersHeld(asset string) string {
	return `COALESCE((
	           SELECT sum(hold.amount) FROM withdrawal_reservations AS hold
	             JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id
	            WHERE hold.blockchain_id = candidate.blockchain_id
	              AND hold.chain_asset_id = ` + asset + `.id
	              AND hold.status = 'active' AND hold.withdrawal_id <> candidate.id
	              AND holder.source_address IS NULL), 0)
	       * power(10::numeric, ` + asset + `.decimals)`
}

// Node-read numbers and database ids only, never input; sorted so one reading is one statement.
func treasuryValues(reading TreasuryReading) string {
	rows := make([]string, 0, len(reading.Balances)+1)
	for assetID, atomic := range reading.Balances {
		if atomic != nil && atomic.Sign() >= 0 {
			rows = append(rows, fmt.Sprintf("('%s'::uuid, %s::numeric)", assetID, atomic))
		}
	}
	sort.Strings(rows)
	return strings.Join(append([]string{"(NULL::uuid, NULL::numeric)"}, rows...), ", ")
}

func (reading TreasuryReading) assetIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(reading.Balances))
	for assetID := range reading.Balances {
		ids = append(ids, assetID)
	}
	return ids
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund waits unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	reading TreasuryReading, maximumFeeSun *big.Int,
) (*Execution, error) {
	return s.claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{
		CandidateFilter: `
			          AND NOT ` + treasuryHeldBack(reading, maximumFeeSun),
	})
}

// The fence, under the native account lock every Tron signing takes: the gate can race a replica.
func checkTreasury(tx *gorm.DB, lease Lease, reading TreasuryReading, maximumFeeSun *big.Int) error {
	var heldBack bool
	if err := tx.Raw(`SELECT `+treasuryHeldBack(reading, maximumFeeSun)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		lease.WithdrawalID).Row().Scan(&heldBack); err != nil {
		return fmt.Errorf("check the Tron treasury: %w", err)
	}
	if heldBack {
		return ErrTreasuryUnderfunded
	}
	return nil
}

// Names why a payout waits: an unclaimed row records nothing on its own. Only assets this reading saw.
func (s *Store) markTreasuryHeldBack(
	ctx context.Context, networkIDs []uuid.UUID, reading TreasuryReading, maximumFeeSun *big.Int,
) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ?
		   AND candidate.chain_asset_id IN ?
		   AND candidate.status = 'queued' AND candidate.kind <> 'sweep'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND `+treasuryHeldBack(reading, maximumFeeSun),
		treasuryHeldBackCode, networkIDs, reading.assetIDs(), treasuryHeldBackCode).Error; err != nil {
		return fmt.Errorf("record the Tron payouts waiting on the treasury: %w", err)
	}
	return nil
}

type treasuryAsset struct {
	ID       uuid.UUID `gorm:"column:id"`
	Contract *string   `gorm:"column:contract"`
}

// The assets a due payout or gas top-up needs read, native first and always; none lets an idle cycle skip the node.
// A sweep leaves a deposit address, so a queued one asks nothing of the treasury.
func (s *Store) dueTreasuryAssets(ctx context.Context, networkIDs []uuid.UUID) ([]treasuryAsset, error) {
	var assets []treasuryAsset
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT asset.id, asset.identity ->> 'contract_address' AS contract,
		       asset.standard <> 'native' AS token
		  FROM withdrawals AS withdrawal
		  JOIN chain_assets AS asset
		    ON asset.blockchain_id = withdrawal.blockchain_id
		   AND (asset.id = withdrawal.chain_asset_id OR asset.standard = 'native')
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'queued' AND withdrawal.kind <> 'sweep'
		   AND (withdrawal.next_attempt_at IS NULL OR withdrawal.next_attempt_at <= clock_timestamp())
		   AND withdrawal.attempt_count < withdrawal.max_attempts
		   AND asset.standard IN ('native', 'tron_trc20')`+notHeldOverTheFeeLimit("withdrawal")+`
		 ORDER BY token, asset.id
	`, networkIDs).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("look for a due Tron withdrawal: %w", err)
	}
	return assets, nil
}

// A failed token read leaves that token unread, so only its payouts wait; without TRX nothing pays.
func (w *Worker) readTreasury(ctx context.Context, assets []treasuryAsset) (TreasuryReading, error) {
	reading := TreasuryReading{Balances: make(map[uuid.UUID]*big.Int, len(assets))}
	var failed []error
	for _, asset := range assets {
		var (
			balance *big.Int
			err     error
		)
		if asset.Contract == nil {
			balance, err = w.node.AccountBalanceAtHead(ctx, w.signer.Address())
		} else {
			balance, err = w.node.TRC20BalanceAtHead(ctx, *asset.Contract, w.signer.Address())
		}
		if err == nil && (balance == nil || balance.Sign() < 0) {
			err = errors.New("the Tron node returned no usable treasury balance")
		}
		if err != nil && asset.Contract == nil {
			return TreasuryReading{}, err
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the Tron treasury's %s balance: %w", *asset.Contract, err))
			continue
		}
		reading.Balances[asset.ID] = new(big.Int).Set(balance)
	}
	return reading, errors.Join(failed...)
}

// The held fee covers a TRC-20 call's fee limit and bandwidth, so a token payout needs no more.
func (w *Worker) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	if w == nil || w.config.MaximumFeeSun == nil {
		return nil
	}
	fee := new(big.Int).Set(w.config.MaximumFeeSun)
	ceiling := treasurycustody.PayoutCeiling{Fee: fee, TokenFee: fee, LedgerFee: fee}
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling, len(w.config.NetworkIDs))
	for _, networkID := range w.config.NetworkIDs {
		ceilings[networkID] = ceiling
	}
	return ceilings
}
