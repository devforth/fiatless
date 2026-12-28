package confirmationworker

import (
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// holdCredits keeps the payment's holds in step with its credits, in the transaction that confirms it: with
// HOLD_PAYMENTS on, a credit no confirmation of this payment ever named opens one, and the event names it. A payment
// told before the setting was on, or before the upgrade, never gets one.
func holdCredits(tx *gorm.DB, payment *models.ChainTransaction, credits []statusOutboxCredit) error {
	// Wallets, assets and amounts, of the credits with a hold and of those without.
	var held, fresh [3][]string
	for _, credit := range credits {
		into := &fresh
		if credit.HeldPaymentID != "" {
			into = &held
		}
		for column, value := range []string{credit.WalletID, credit.AssetID, credit.Amount} {
			into[column] = append(into[column], value)
		}
	}
	if len(held[0]) > 0 {
		// Until an address is named the question follows the payment; from then on its amount only falls.
		if err := tx.Exec(`
			UPDATE payment_holds AS hold SET amount = credit.amount
			  FROM unnest(?::uuid[], ?::uuid[], ?::numeric[]) AS credit (wallet_id, asset_id, amount)
			 WHERE hold.chain_transaction_id = ? AND hold.deposit_wallet_id = credit.wallet_id
			   AND hold.chain_asset_id = credit.asset_id AND (
			       hold.status = 'waiting' AND hold.amount <> credit.amount OR
			       hold.status IN ('needs_approval', 'sending') AND hold.amount > credit.amount)`,
			textArray(held[0]), textArray(held[1]), textArray(held[2]), payment.ID).Error; err != nil {
			return fmt.Errorf("restate the payment's holds: %w", err)
		}
	}
	if len(fresh[0]) == 0 || !outbound.HoldPayments.Load() {
		return nil
	}
	var opened []struct {
		ID       uuid.UUID `gorm:"column:id"`
		WalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		AssetID  uuid.UUID `gorm:"column:chain_asset_id"`
	}
	// The confirmation holds the payment's row, so nobody else opens its holds and a refused insert is a fault.
	if err := tx.Raw(`
		WITH told AS MATERIALIZED (
		     SELECT credit->>'wallet_id' AS wallet_id, credit->>'asset_id' AS asset_id
		       FROM outbox_events AS confirmed
		      CROSS JOIN LATERAL jsonb_array_elements(confirmed.payload->'credits') AS credit
		      WHERE confirmed.aggregate_type = 'chain_transaction' AND confirmed.aggregate_id = ?
		        AND confirmed.event_type = 'transaction.confirmed'
		)
		INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount, reason)
		SELECT ?, ?, credit.wallet_id, credit.asset_id, credit.amount,
		       CASE WHEN `+sqlfrag.MoneyLeft("opened")+` THEN '`+outbound.ReasonMoneyLeft+`' END
		  FROM unnest(?::uuid[], ?::uuid[], ?::numeric[]) AS credit (wallet_id, asset_id, amount)
		 CROSS JOIN LATERAL (SELECT gen_random_uuid() AS id, ?::uuid AS chain_transaction_id, credit.wallet_id AS deposit_wallet_id,
		                            credit.asset_id AS chain_asset_id) AS opened
		 WHERE (credit.wallet_id::text, credit.asset_id::text) NOT IN (SELECT told.wallet_id, told.asset_id FROM told)
		RETURNING id, deposit_wallet_id, chain_asset_id`, payment.ID.String(), payment.BlockchainID, payment.ID,
		textArray(fresh[0]), textArray(fresh[1]), textArray(fresh[2]), payment.ID).Scan(&opened).Error; err != nil {
		return fmt.Errorf("hold the payment for the shop's answer: %w", err)
	}
	ids := make(map[[2]string]string, len(opened))
	for _, hold := range opened {
		ids[[2]string{hold.WalletID.String(), hold.AssetID.String()}] = hold.ID.String()
	}
	for index, credit := range credits {
		if id, ok := ids[[2]string{credit.WalletID, credit.AssetID}]; ok {
			credits[index].HeldPaymentID = id
		}
	}
	return nil
}
