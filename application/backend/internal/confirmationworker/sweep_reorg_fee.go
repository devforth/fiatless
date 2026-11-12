package confirmationworker

import (
	"errors"
	"fmt"

	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The fee a leg's re-inclusion charged, and the ledger's debit of it when there is one.
type reincludedSweepFee struct {
	amount    string
	postingID *uuid.UUID
}

// A re-inclusion charges its own block's fee: past the leg's share of the hold it names the excess, as the first
// settlement does, and the case records it beside that settlement. An unknown fee has nothing to compare.
func chargeReincludedSweepFee(
	tx *gorm.DB,
	reorgCase models.EVMSweepCanonicalReorgCase,
	transaction *models.ChainTransaction,
) (*reincludedSweepFee, error) {
	if transaction.Fee == nil {
		return nil, nil
	}
	var hold struct {
		AccountID uuid.UUID `gorm:"column:project_asset_account_id"`
		AssetID   uuid.UUID `gorm:"column:native_chain_asset_id"`
		Remaining string    `gorm:"column:remaining"`
	}
	// What the hold covers once its other legs are charged, as the first settlement read it.
	if err := tx.Raw(`
		SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
		       GREATEST(reservation.amount - COALESCE((
		           SELECT sum(settlement.amount)
		             FROM evm_sweep_fee_settlements AS settlement
		            WHERE settlement.fee_reservation_id = reservation.id
		              AND settlement.evm_sweep_leg_execution_id <> ?), 0), 0)::text AS remaining
		  FROM evm_sweep_fee_reservations AS reservation
		 WHERE reservation.id = ?`, reorgCase.EVMSweepLegExecutionID, reorgCase.FeeReservationID).
		Scan(&hold).Error; err != nil {
		return nil, fmt.Errorf("read the re-included EVM sweep leg's fee hold: %w", err)
	}
	if hold.AccountID == uuid.Nil {
		return nil, errors.New("the re-included EVM sweep leg has no fee hold")
	}
	charged := transaction.Fee.String()
	if err := raiseReincludedOverrun(tx, "fee_hold_overrun", transaction.ID, hold.AssetID, hold.Remaining, charged); err != nil {
		return nil, err
	}
	var posting struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := tx.Raw(`
		SELECT posting.id
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ? AND event.status = 'canonical'
		   AND posting.project_asset_account_id = ?
		   AND posting.role = 'network_fee' AND posting.direction = 'debit'
		 ORDER BY posting.created_at DESC, posting.id
		 LIMIT 1`, transaction.ID, hold.AccountID).Scan(&posting).Error; err != nil {
		return nil, fmt.Errorf("find the re-included EVM sweep leg's fee posting: %w", err)
	}
	fee := &reincludedSweepFee{amount: charged}
	if posting.ID != uuid.Nil {
		fee.postingID = &posting.ID
	}
	return fee, nil
}

// A first inclusion that overran already named this transaction's overrun, and an incident never changes.
func raiseReincludedOverrun(tx *gorm.DB, kind string, transactionID, assetID uuid.UUID, held, charged string) error {
	raise, unnamed := outbound.RaiseFeeHoldOverrun, outbound.ErrFeeOverrunUnnamed
	if kind == "rent_hold_overrun" {
		raise, unnamed = outbound.RaiseRentHoldOverrun, outbound.ErrRentOverrunUnnamed
	}
	err := raise(tx, transactionID, assetID, held, charged)
	if !errors.Is(err, unnamed) {
		return err
	}
	var named bool
	if lookup := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM treasury_incidents
		                WHERE chain_transaction_id = ? AND chain_asset_id = ? AND kind = ?)`,
		transactionID, assetID, kind).Row().Scan(&named); lookup != nil {
		return fmt.Errorf("check the earlier %s: %w", kind, lookup)
	}
	if named {
		return nil
	}
	return err
}
