package xrploutbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrTrustLineRefused means an issued-currency payment cannot be made, and it is
// returned BEFORE the signing key is touched.
//
// # Why this is not just "let the node reject it"
//
// An issued payment to a destination with no trust line, or a frozen one, or an
// unauthorized one, does not bounce. It is INCLUDED in a ledger, burns its fee,
// and delivers nothing. So a lane that discovers these by submitting pays for
// every discovery, and because the condition is permanent rather than transient,
// it pays again on every retry until the withdrawal exhausts its attempts.
//
// Every refusal carries a reason CODE rather than only prose. They are different
// operator jobs — provision a line, ask the issuer to unfreeze, get authorized,
// raise a limit, fund the reserve — and a single "cannot pay" would name none of
// them.
var ErrTrustLineRefused = errors.New("XRPL issued currency cannot be paid")

// ErrReserveUnmet means the source account's spendable XRP does not cover the
// transaction fee.
//
// A separate sentinel from ErrTrustLineRefused because it is about a DIFFERENT
// asset. An account can hold a perfectly good IOU balance on a perfectly good
// trust line and still be unable to move any of it, because the fee is XRP and
// XRP inside the account's own reserve is not spendable. Collapsing the two
// would send an operator to look at the trust line when the fix is to send the
// account some XRP.
var ErrReserveUnmet = errors.New("XRPL account cannot fund the transaction fee")

// The refusal codes migration 93's xrpl_trust_line_refusal returns. They are
// restated here so a caller can branch on one without matching on prose, and so
// a rename in SQL breaks a test rather than a production branch silently.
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
// before anything is signed.
//
// It asks the DATABASE rather than re-deriving the rules here, and the same
// function migration 94's insert trigger asks. That is deliberate: the trigger
// is the backstop that no code path can skip, and this call is the early exit
// that keeps the key unused and gives the operator the reason. Two copies of the
// rule would eventually disagree, and the one that disagreed in the permissive
// direction would be the one that signed.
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
		// NULL is "never observed", not "zero". Treating an unobserved account as
		// solvent is exactly the fail-open this check exists to close.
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

// RecordTrustLine persists one observation, moving forward only.
//
// A line the node does not report is recorded as a zero limit and a zero
// balance rather than as no row, because "we looked and it is not there" and "we
// have never looked" are different facts and only the second is a reason to go
// and look.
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
	// RowsAffected 0 means the stored observation is NEWER, which is not an
	// error: two replicas reading differently-lagged nodes race here, and the
	// older reading losing is the whole point of the WHERE clause.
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
// reserve-bearing object — which is what creating a trust line costs it.
//
// False for an account nobody has observed. That is the fail-closed direction:
// the alternative answer to "I have never looked" is "go ahead", and the TrustSet
// it would authorise fails with tecINSUFFICIENT_RESERVE after burning its fee.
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
