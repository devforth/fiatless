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

// What the chain charges a payout's signer beside the principal: its settlement posting's role, its hold's purpose, the
// incident of an overrun, and the landed transaction's effects it is made of.
type settledCharge struct {
	role             models.LedgerPostingRole
	purpose, overrun string
	effects          string
}

var (
	settledPrincipal = settledCharge{role: models.LedgerPostingRolePrincipal}

	settledFee = settledCharge{models.LedgerPostingRoleNetworkFee, "network_fee", "fee_hold_overrun",
		` AND effect.kind = 'fee' AND effect.address = landed.sender_address`}
	// The effects public.withdrawal_rent_charged sums.
	settledRent = settledCharge{models.LedgerPostingRoleRent, "account_rent", "rent_hold_overrun",
		` AND effect.kind = 'balance_delta' AND EXISTS (
		    SELECT 1 FROM chain_signer_bindings AS signer
		      JOIN chain_assets AS native ON native.blockchain_id = signer.blockchain_id AND native.asset_key = 'native'
		     WHERE signer.blockchain_id = effect.blockchain_id AND signer.main_address = effect.address
		       AND native.id = effect.chain_asset_id)`}
)

// The hold of the payout's attempt that landed.
const landedHold = `
	  FROM withdrawal_reservations AS hold
	  JOIN signed_transaction_intents AS intent
	    ON intent.withdrawal_id = hold.withdrawal_id AND intent.signing_generation = hold.generation
	 WHERE hold.withdrawal_id = ? AND intent.tx_hash = ? AND hold.purpose = ?`

// A settled payout is on chain again after a reorg. By the transaction it settled on: what it paid stands as settled,
// and its fee and rent follow the block that holds them now, since no door can lower the ledger. By another version it
// signed: the settlement goes back, and that transaction's own movement of the treasury posts in its place.
func (p *Processor) followSettledPayout(tx *gorm.DB, transaction *models.ChainTransaction, now time.Time) error {
	var others []uuid.UUID
	if err := tx.Raw(`
		SELECT id FROM withdrawals
		 WHERE id = ANY (ARRAY(SELECT payout.id FROM `+outbound.AnotherVersionLanded("?")+`)) AND status = 'confirmed'
		   FOR UPDATE`, transaction.ID, transaction.ID).Scan(&others).Error; err != nil {
		return fmt.Errorf("find the settled payout whose other version landed: %w", err)
	}
	for _, payout := range others {
		// The ownership query reads this row.
		if err := outbound.LinkWithdrawalLedgerRole(tx, "settled", payout, transaction.ID, transaction.BlockchainID,
			now); err != nil {
			return err
		}
		for _, charge := range []settledCharge{settledPrincipal, settledFee, settledRent} {
			if err := p.followCharge(tx, transaction, payout, charge, ledger.ExactAmount{}, now); err != nil {
				return err
			}
		}
	}
	var payouts []struct {
		ID        uuid.UUID
		Principal *string
	}
	if err := tx.Raw(`
		SELECT payout.id, principal.amount::text AS principal
		  FROM withdrawals AS payout
		  LEFT JOIN ledger_postings AS principal
		    ON principal.withdrawal_id = payout.id AND principal.source_type = 'withdrawal_settlement'
		   AND principal.role = 'principal' AND payout.status = 'confirmed'
		 WHERE payout.chain_transaction_id = ? AND payout.kind = 'payout' AND payout.status IN ('confirmed', 'failed')
		   AND NOT `+paidByAnother+`
		   FOR UPDATE OF payout`, transaction.ID).Scan(&payouts).Error; err != nil {
		return fmt.Errorf("find the settled payout that landed again: %w", err)
	}
	for _, landed := range payouts {
		payout := landed.ID
		if landed.Principal != nil {
			principal, err := ledger.ParseExactAmount(*landed.Principal)
			if err != nil {
				return fmt.Errorf("read what the payout paid: %w", err)
			}
			if err := p.followCharge(tx, transaction, payout, settledPrincipal, principal, now); err != nil {
				return err
			}
		}
		// An unknown fee keeps the settled one.
		if transaction.Fee != nil {
			if err := p.followCharge(tx, transaction, payout, settledFee, *transaction.Fee, now); err != nil {
				return err
			}
		}
		var rent []string
		if err := tx.Raw(`SELECT public.withdrawal_rent_charged(hold.withdrawal_id, ?)::text`+landedHold,
			transaction.ID, payout, transaction.TxHash, settledRent.purpose).Scan(&rent).Error; err != nil {
			return fmt.Errorf("read the rent the landing charged: %w", err)
		}
		for _, charged := range rent {
			landed, err := ledger.ParseExactAmount(charged)
			if err != nil || landed.Coefficient().Sign() < 0 {
				return fmt.Errorf("the landing charged its signer rent of %q", charged)
			}
			if err := p.followCharge(tx, transaction, payout, settledRent, landed, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// Leaves one live charge, the landed one: the settlement posting while the landing charged its amount, else the
// transaction's own effects. An earlier landing or reorg may have turned either back, so each is turned as needed.
func (p *Processor) followCharge(
	tx *gorm.DB, transaction *models.ChainTransaction, payout uuid.UUID, charge settledCharge, landed ledger.ExactAmount,
	now time.Time,
) error {
	var roots []models.LedgerPosting
	// At most one (uq_ledger_postings_withdrawal); a free landing settled none.
	if err := tx.Where("withdrawal_id = ? AND source_type = ? AND role = ?", payout,
		models.LedgerPostingSourceWithdrawalSettlement, charge.role).Find(&roots).Error; err != nil {
		return fmt.Errorf("load the settled %s: %w", charge.role, err)
	}
	asSettled := false
	var turned []models.LedgerPosting
	for _, root := range roots {
		asSettled = root.Amount.Cmp(landed) == 0
		leaf, err := lockPostingChainLeaf(tx, root)
		if err != nil {
			return err
		}
		if (leaf.Direction == root.Direction) != asSettled {
			turned = append(turned, leaf)
		}
	}
	if !asSettled && !landed.IsZero() {
		posted, err := p.postLandedCharge(tx, transaction, payout, charge, landed, now)
		if err != nil {
			return err
		}
		for _, effect := range posted {
			if effect.leaf.Direction != effect.root.Direction {
				turned = append(turned, effect.leaf)
			}
		}
	}
	if len(turned) == 0 {
		return nil
	}
	auditID, err := appendChainEffectCycleAudit(tx, p.workerID, transaction.ID, transaction.TxHash,
		transaction.InclusionBlockHash, "ledger.settled_charge.followed", "canonical_chain_reinclusion", now)
	if err != nil {
		return err
	}
	if err := appendExactPostingReversals(tx, p.workerID, turned, auditID, now); err != nil {
		return fmt.Errorf("follow the landed %s: %w", charge.role, err)
	}
	return nil
}

// The settlement of the payout whose transaction a reorg took, where a later landing had put its own charge in place of
// it: turned back, its debits stand until the payout lands again, so no other payout spends the money. A payout failed
// since owes its fee alone.
func turnedSettlement(tx *gorm.DB, transactionID uuid.UUID) ([]models.LedgerPosting, error) {
	var roots []models.LedgerPosting
	if err := tx.Raw(`
		SELECT settled.*
		  FROM withdrawals AS payout
		 CROSS JOIN LATERAL (SELECT * FROM ledger_postings WHERE withdrawal_id = payout.id OFFSET 0) AS settled
		 WHERE payout.id = ANY (ARRAY(
		           SELECT payout.id FROM `+outbound.AnotherVersionLanded("?")+`
		            UNION ALL
		           SELECT id FROM withdrawals WHERE chain_transaction_id = ?))
		   AND payout.kind = 'payout' AND `+outbound.OffChain("payout")+`
		   AND (payout.status = 'confirmed' OR settled.role = 'network_fee')
		   FOR UPDATE OF payout`, transactionID, transactionID, transactionID).Scan(&roots).Error; err != nil {
		return nil, fmt.Errorf("find the settlement of the payout the reorg took: %w", err)
	}
	leaves, err := lockPostingChainLeaves(tx, roots)
	if err != nil {
		return nil, err
	}
	var turned []models.LedgerPosting
	for _, root := range roots {
		if leaf := leaves[root.ID]; leaf.Direction != root.Direction {
			turned = append(turned, leaf)
		}
	}
	return turned, nil
}

func (p *Processor) postLandedCharge(
	tx *gorm.DB, transaction *models.ChainTransaction, payout uuid.UUID, charge settledCharge, landed ledger.ExactAmount,
	now time.Time,
) ([]postedEffect, error) {
	var effects []confirmedEffectRow
	if err := tx.Raw(`
		SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id, effect.amount::text AS amount,
		       effect.kind, COALESCE(event.event_time, clock_timestamp()) AS effective_at, effect.effect_index
		  FROM chain_transactions AS landed
		  JOIN chain_events AS event ON event.chain_transaction_id = landed.id
		  JOIN chain_effects AS effect ON effect.event_id = event.id
		 WHERE landed.id = ?`+settledEvents+charge.effects+`
		 ORDER BY effect.id`, transaction.ID).Scan(&effects).Error; err != nil {
		return nil, fmt.Errorf("load the landed %s: %w", charge.role, err)
	}
	unexplained := landed
	for _, effect := range effects {
		amount, err := ledger.ParseExactAmount(effect.Amount)
		if err == nil {
			unexplained, err = unexplained.Add(amount)
		}
		if err != nil {
			return nil, fmt.Errorf("add up the landed %s: %w", charge.role, err)
		}
	}
	if !unexplained.IsZero() {
		return nil, fmt.Errorf("the landed %s of %s is %s more than its effects", charge.role, landed, unexplained)
	}
	var holds []struct {
		Held    string    `gorm:"column:held"`
		AssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	if err := tx.Raw(`SELECT hold.amount::text AS held, hold.chain_asset_id`+landedHold,
		payout, transaction.TxHash, charge.purpose).Scan(&holds).Error; err != nil {
		return nil, fmt.Errorf("read the landed attempt's %s hold: %w", charge.role, err)
	}
	// Past its hold, as settlement does: beside the incident naming the overrun.
	for _, hold := range holds {
		if err := raiseLandedOverrun(tx, charge, transaction.ID, hold.AssetID, hold.Held, landed.String()); err != nil {
			return nil, err
		}
	}
	return p.postEffects(tx, effects, now)
}

// An earlier landing that overran already named this transaction's overrun, and an incident never changes.
func raiseLandedOverrun(tx *gorm.DB, charge settledCharge, transactionID, assetID uuid.UUID, held, charged string) error {
	raise := outbound.RaiseFeeHoldOverrun
	if charge.role == models.LedgerPostingRoleRent {
		raise = outbound.RaiseRentHoldOverrun
	}
	err := raise(tx, transactionID, assetID, held, charged)
	if !errors.Is(err, outbound.ErrFeeOverrunUnnamed) && !errors.Is(err, outbound.ErrRentOverrunUnnamed) {
		return err
	}
	var named bool
	if lookup := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM treasury_incidents
		                WHERE chain_transaction_id = ? AND chain_asset_id = ? AND kind = ?)`,
		transactionID, assetID, charge.overrun).Row().Scan(&named); lookup != nil {
		return fmt.Errorf("check the earlier %s: %w", charge.overrun, lookup)
	}
	if named {
		return nil
	}
	return err
}
