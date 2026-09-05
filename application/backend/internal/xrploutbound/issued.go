package xrploutbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrTrustLineRefused means an issued-currency payment cannot be made; it is
// returned before the signing key is touched. Such a payment does not bounce:
// it is included, burns its fee and delivers nothing, on every retry. The
// reason code names the operator's job (provision, unfreeze, authorize, raise a
// limit, fund the reserve).
var ErrTrustLineRefused = errors.New("XRPL issued currency cannot be paid")

// ErrReserveUnmet means the source account's spendable XRP does not cover the
// fee. A separate sentinel because the fix is XRP, not the trust line: an
// account can hold a good IOU balance and still be unable to move it.
var ErrReserveUnmet = errors.New("XRPL account cannot fund the transaction fee")

// The refusal codes xrpl_trust_line_refusal returns, restated so a caller can
// branch on one without matching prose.
const (
	RefusalNotProvisioned      = "trust_line_is_not_provisioned"
	RefusalIssuerFroze         = "trust_line_is_frozen_by_the_issuer"
	RefusalWeFroze             = "trust_line_is_frozen_by_this_deployment"
	RefusalUnauthorized        = "holder_is_not_authorized_by_the_issuer"
	RefusalBalanceInsufficient = "trust_line_balance_is_insufficient"
	RefusalNoRoom              = "trust_line_limit_leaves_no_room"
	RefusalIssuerNotApproved   = "issuer_is_not_approved"
	RefusalNotIssuedCurrency   = "asset_is_not_an_xrpl_issued_currency"
)

// checkIssuedPayment refuses an issued-currency payment that cannot succeed,
// before anything is signed. It asks the same SQL functions the
// xrpl_transaction_intents_validate trigger asks, so the rule has one copy;
// this call is the early exit that keeps the key unused and gives the operator
// the reason.
func checkIssuedPayment(tx *gorm.DB, execution Execution, feeDrops int64) error {
	if !execution.IsIssued() {
		return nil
	}
	if err := refuseTrustLine(
		tx, execution, execution.SourceAddress, "send", "source"); err != nil {
		return err
	}
	if err := refuseTrustLine(
		tx, execution, execution.DestinationAddress, "receive", "destination"); err != nil {
		return err
	}

	var spendable *int64
	if err := tx.Raw(`SELECT xrpl_account_spendable_drops(?, ?)`,
		execution.Lease.BlockchainID, execution.SourceAddress).Scan(&spendable).Error; err != nil {
		return fmt.Errorf("read the XRPL source account reserve: %w", err)
	}
	if spendable == nil {
		// NULL is "never observed", not "zero"; an unobserved account must not
		// read as solvent.
		return fmt.Errorf("%w: %s has no observed XRP reserve state",
			ErrReserveUnmet, execution.SourceAddress)
	}
	if *spendable < feeDrops {
		return fmt.Errorf(
			"%w: %s has %d spendable drops outside its reserve and the fee is %d",
			ErrReserveUnmet, execution.SourceAddress, *spendable, feeDrops)
	}
	return nil
}

func refuseTrustLine(
	tx *gorm.DB, execution Execution, address, direction, role string,
) error {
	var refusal *string
	if err := tx.Raw(`SELECT xrpl_trust_line_refusal(?, ?, ?, ?::numeric, ?)`,
		execution.Lease.BlockchainID, address, execution.Lease.ChainAssetID,
		execution.Amount, direction).Scan(&refusal).Error; err != nil {
		return fmt.Errorf("check the XRPL %s trust line: %w", role, err)
	}
	if refusal == nil {
		return nil
	}
	return fmt.Errorf("%w: %s %s: %s",
		ErrTrustLineRefused, role, address, *refusal)
}

// TrustLineObservation is one account's trust line for one issued asset, as the
// node reports it.
type TrustLineObservation struct {
	BlockchainID   uuid.UUID
	Address        string
	ChainAssetID   uuid.UUID
	Limit          string
	Balance        string
	Frozen         bool
	PeerFrozen     bool
	Authorized     bool
	ObservedLedger uint32
}

// RecordTrustLine persists one observation, moving forward only. A line the
// node does not report is recorded as a zero limit and balance, not as no row:
// "not there" and "never looked" are different facts.
func (s *Store) RecordTrustLine(ctx context.Context, observation TrustLineObservation) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidStore
	}
	if observation.BlockchainID == uuid.Nil || observation.ChainAssetID == uuid.Nil ||
		observation.Address == "" || observation.ObservedLedger == 0 {
		return fmt.Errorf("%w: incomplete XRPL trust line observation", ErrInvalidStore)
	}
	result := s.db.WithContext(ctx).Exec(`
		INSERT INTO xrpl_trust_lines (
			blockchain_id, account_address, chain_asset_id,
			trust_limit, balance, frozen, peer_frozen, authorized,
			observed_ledger, observed_at
		) VALUES (?, ?, ?, ?::numeric, ?::numeric, ?, ?, ?, ?, clock_timestamp())
		ON CONFLICT (blockchain_id, account_address, chain_asset_id) DO UPDATE
		   SET trust_limit = EXCLUDED.trust_limit,
		       balance = EXCLUDED.balance,
		       frozen = EXCLUDED.frozen,
		       peer_frozen = EXCLUDED.peer_frozen,
		       authorized = EXCLUDED.authorized,
		       observed_ledger = EXCLUDED.observed_ledger,
		       observed_at = EXCLUDED.observed_at
		 WHERE EXCLUDED.observed_ledger >= xrpl_trust_lines.observed_ledger
	`, observation.BlockchainID, observation.Address, observation.ChainAssetID,
		observation.Limit, observation.Balance, observation.Frozen,
		observation.PeerFrozen, observation.Authorized, int64(observation.ObservedLedger))
	if result.Error != nil {
		return fmt.Errorf("record the XRPL trust line: %w", result.Error)
	}
	// RowsAffected 0 means the stored observation is newer: two replicas on
	// differently-lagged nodes race here and the older reading loses.
	return nil
}

// ReserveObservation is one account's XRP position and the network's reserve
// parameters, read together.
type ReserveObservation struct {
	BlockchainID   uuid.UUID
	Address        string
	BalanceDrops   int64
	OwnerCount     int64
	BaseDrops      int64
	IncrementDrops int64
	ObservedLedger uint32
}

// RecordReserve persists one account reserve observation, moving forward only.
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

// CanFundTrustLine reports whether the account could afford one more
// reserve-bearing object. False for an account nobody has observed: the
// TrustSet would fail with tecINSUFFICIENT_RESERVE after burning its fee.
func (s *Store) CanFundTrustLine(
	ctx context.Context, blockchainID uuid.UUID, address string,
) (bool, error) {
	if s == nil || s.db == nil || ctx == nil {
		return false, ErrInvalidStore
	}
	var canFund bool
	if err := s.db.WithContext(ctx).Raw(
		`SELECT xrpl_account_can_fund_trust_line(?, ?)`, blockchainID, address).
		Scan(&canFund).Error; err != nil {
		return false, fmt.Errorf("check the XRPL trust line reserve: %w", err)
	}
	return canFund, nil
}
