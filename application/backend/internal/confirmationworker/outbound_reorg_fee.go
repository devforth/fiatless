package confirmationworker

import (
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A re-inclusion charges its own block's fee: the settled fee comes back off, exactly, and the
// transaction's live signer fee effect posts instead. Runs after the case's exact re-debits.
func (p *Processor) rederiveOutboundNetworkFee(
	tx *gorm.DB,
	reorgCase models.OutboundCanonicalReorgCase,
	transaction *models.ChainTransaction,
	auditID uuid.UUID,
	now time.Time,
) error {
	// Unsettled, the settlement reads the new fee itself; an unknown fee keeps the settled one.
	if (reorgCase.FormerWithdrawalStatus != models.WithdrawalStatusConfirmed &&
		reorgCase.FormerWithdrawalStatus != models.WithdrawalStatusFailed) || transaction.Fee == nil {
		return nil
	}
	var roots []models.LedgerPosting
	if err := tx.Where("withdrawal_id = ? AND source_type = ? AND role = ?", reorgCase.WithdrawalID,
		models.LedgerPostingSourceWithdrawalSettlement, models.LedgerPostingRoleNetworkFee).
		Find(&roots).Error; err != nil {
		return fmt.Errorf("load the settled network fee: %w", err)
	}
	// At most one (uq_ledger_postings_withdrawal); a free first inclusion settled none.
	settled := ledger.ExactAmount{}
	if len(roots) == 1 {
		settled = roots[0].Amount
	}
	if settled.Cmp(*transaction.Fee) == 0 {
		return nil
	}
	if len(roots) == 1 {
		leaf, err := lockPostingChainLeaf(tx, roots[0])
		if err != nil {
			return err
		}
		if leaf.Direction != models.LedgerPostingDirectionDebit {
			return errors.New("the settled network fee is not currently debited")
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("take back the settled network fee: %w", err)
		}
	}
	if transaction.Fee.IsZero() {
		return nil
	}
	if transaction.SenderAddress == nil {
		return errors.New("a re-included payout names no sender to charge its fee")
	}
	var effects []confirmedEffectRow
	if err := tx.Raw(`
		SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount, effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at, effect.effect_index
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ?
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND effect.kind = 'fee' AND effect.address = ?
		 ORDER BY effect.id`, transaction.ID, *transaction.SenderAddress).
		Scan(&effects).Error; err != nil {
		return fmt.Errorf("load the re-inclusion's fee effect: %w", err)
	}
	if len(effects) != 1 {
		return fmt.Errorf("a re-included payout has %d live signer fee effects, want 1", len(effects))
	}
	charged, err := ledger.ParseExactAmount(effects[0].Amount)
	if err != nil || charged.Cmp(transaction.Fee.Neg()) != 0 ||
		(len(roots) == 1 && effects[0].ChainAssetID != roots[0].ChainAssetID) {
		return errors.New("the re-inclusion's fee effect differs from its recorded fee")
	}
	var holds []struct {
		Held    string    `gorm:"column:held"`
		AssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	if err := tx.Raw(`
		SELECT hold.amount::text AS held, hold.chain_asset_id
		  FROM withdrawal_reservations AS hold
		  JOIN signed_transaction_intents AS intent ON intent.id = ?
		 WHERE hold.withdrawal_id = ? AND hold.generation = intent.signing_generation
		   AND hold.purpose = 'network_fee'`, reorgCase.SignedTransactionIntentID, reorgCase.WithdrawalID).
		Scan(&holds).Error; err != nil {
		return fmt.Errorf("read the landed attempt's fee hold: %w", err)
	}
	// Past its hold, as settlement does: beside the incident naming the overrun.
	if len(holds) == 1 {
		if err := raiseReincludedOverrun(
			tx, "fee_hold_overrun", transaction.ID, holds[0].AssetID, holds[0].Held, transaction.Fee.String()); err != nil {
			return err
		}
	}
	posted, err := p.postEffects(tx, effects, now)
	if err != nil {
		return err
	}
	if posted[0].leaf.Direction == posted[0].root.Direction {
		return nil
	}
	// Posted by an earlier cycle and reversed by the reorg since: re-apply it.
	return appendExactPostingReversal(tx, p.workerID, posted[0].leaf, auditID, now)
}

// So does its rent, where the landed attempt held some to open an account: the settled rent comes back off and the
// signer's lamport delta beyond the fee, the rent withdrawal_rent_charged reads, posts instead. Same outcome only.
func (p *Processor) rederiveOutboundRent(
	tx *gorm.DB,
	reorgCase models.OutboundCanonicalReorgCase,
	transaction *models.ChainTransaction,
	auditID uuid.UUID,
	now time.Time,
) error {
	if reorgCase.FormerWithdrawalStatus != models.WithdrawalStatusConfirmed {
		return nil
	}
	var rent []struct {
		Charged string    `gorm:"column:charged"`
		Held    string    `gorm:"column:held"`
		AssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	if err := tx.Raw(`
		SELECT public.withdrawal_rent_charged(hold.withdrawal_id, ?)::text AS charged, hold.amount::text AS held,
		       hold.chain_asset_id
		  FROM withdrawal_reservations AS hold
		  JOIN signed_transaction_intents AS intent ON intent.id = ?
		 WHERE hold.withdrawal_id = ? AND hold.generation = intent.signing_generation
		   AND hold.purpose = 'account_rent'`, transaction.ID, reorgCase.SignedTransactionIntentID,
		reorgCase.WithdrawalID).Scan(&rent).Error; err != nil {
		return fmt.Errorf("read the re-inclusion's rent: %w", err)
	}
	if len(rent) == 0 {
		return nil
	}
	charged, err := ledger.ParseExactAmount(rent[0].Charged)
	if err != nil || charged.Coefficient().Sign() < 0 {
		return fmt.Errorf("the re-inclusion charged its signer rent of %q", rent[0].Charged)
	}
	var roots []models.LedgerPosting
	if err := tx.Where("withdrawal_id = ? AND source_type = ? AND role = ?", reorgCase.WithdrawalID,
		models.LedgerPostingSourceWithdrawalSettlement, models.LedgerPostingRoleRent).
		Find(&roots).Error; err != nil {
		return fmt.Errorf("load the settled rent: %w", err)
	}
	settled := ledger.ExactAmount{}
	if len(roots) == 1 {
		settled = roots[0].Amount
	}
	if settled.Cmp(charged) == 0 {
		return nil
	}
	if len(roots) == 1 {
		leaf, err := lockPostingChainLeaf(tx, roots[0])
		if err != nil {
			return err
		}
		if leaf.Direction != models.LedgerPostingDirectionDebit {
			return errors.New("the settled rent is not currently debited")
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("take back the settled rent: %w", err)
		}
	}
	if charged.IsZero() {
		return nil
	}
	// The effects withdrawal_rent_charged sums.
	var effects []confirmedEffectRow
	if err := tx.Raw(`
		SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount, effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at, effect.effect_index
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_signer_bindings signer ON signer.blockchain_id = effect.blockchain_id
		  JOIN chain_assets native ON native.blockchain_id = effect.blockchain_id AND native.asset_key = 'native'
		 WHERE event.chain_transaction_id = ?
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND effect.kind = 'balance_delta' AND effect.chain_asset_id = native.id
		   AND effect.address = signer.main_address
		 ORDER BY effect.id`, transaction.ID).Scan(&effects).Error; err != nil {
		return fmt.Errorf("load the re-inclusion's rent effects: %w", err)
	}
	// Past its hold, as settlement does: beside the incident naming the overrun.
	if err := raiseReincludedOverrun(
		tx, "rent_hold_overrun", transaction.ID, rent[0].AssetID, rent[0].Held, charged.String()); err != nil {
		return err
	}
	posted, err := p.postEffects(tx, effects, now)
	if err != nil {
		return err
	}
	for _, effect := range posted {
		if effect.leaf.Direction != effect.root.Direction {
			// Posted by an earlier cycle and reversed by the reorg since: re-apply it.
			if err := appendExactPostingReversal(tx, p.workerID, effect.leaf, auditID, now); err != nil {
				return err
			}
		}
	}
	return nil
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
