package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why a gap credit was not reversed, beside the credit door's refusals.
const (
	GapCreditNotAlarm    = "not_ledger_above_chain"
	GapCreditNotCredited = "credit_not_credited"
	GapCreditElsewhere   = "credit_of_another_address"
	GapCreditOtherAmount = "alarm_is_not_the_credit"

	gapReversalConsoleAction = "admin_console.deposit_gaps.reverse_credit"
	gapReversalAuditAction   = "deposit_gap.credit_reversed"
)

type ReverseGapCreditRequest struct {
	// The open ledger_above_chain incident, and the credited gap it counts again.
	IncidentID, CreditID uuid.UUID
	// What the alarm counts above the chain, as reviewed.
	ExpectedExcess string
	ConsoleDoor
}

type ReversedGapCredit struct {
	CreditID  uuid.UUID `json:"credit_id"`
	NetworkID uuid.UUID `json:"network_id"`
	// The credit's own, whatever the alarm counts.
	Amount    string    `json:"amount"`
	PostingID uuid.UUID `json:"posting_id"`
	DoorAnswer
}

// A deposit_gap_incidents row as the door reads it.
type gapRow struct {
	ID              uuid.UUID  `gorm:"column:id"`
	NetworkID       uuid.UUID  `gorm:"column:blockchain_id"`
	DepositWalletID uuid.UUID  `gorm:"column:deposit_wallet_id"`
	ChainAssetID    uuid.UUID  `gorm:"column:chain_asset_id"`
	Kind            string     `gorm:"column:kind"`
	Status          string     `gorm:"column:status"`
	Delta           string     `gorm:"column:delta"`
	LedgerBalance   string     `gorm:"column:ledger_balance"`
	PostingID       *uuid.UUID `gorm:"column:posting_id"`
	Canonical       bool       `gorm:"column:canonical"`
}

// A gap credit a decoder later recorded again, which named no transaction or another, is reversed whole, under the
// credit door's guards and refuseHiddenLoss: one credit can cover several payments and one alarm count several credits.
// The next comparison closes the alarm, or reads what is left.
func ReverseGapCredit(
	ctx context.Context, db *gorm.DB, request ReverseGapCreditRequest,
) (reversed ReversedGapCredit, err error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return ReversedGapCredit{}, err
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedExcess))
	if err != nil || expected.Coefficient().Sign() <= 0 {
		return ReversedGapCredit{}, fmt.Errorf("%w: expected_excess must be a positive exact amount",
			ErrInvalidConsoleDoor)
	}
	if db == nil || request.IncidentID == uuid.Nil || request.CreditID == uuid.Nil ||
		request.IncidentID == request.CreditID {
		return ReversedGapCredit{}, fmt.Errorf("%w: the alarm and the credit it counts again are required",
			ErrInvalidConsoleDoor)
	}
	refuse := func(code, format string, args ...any) error {
		return &DoorRefusal{Code: code, Message: fmt.Sprintf(format, args...) + "; nothing was reversed"}
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		person, err := ConsoleDoorActor(tx, gapReversalConsoleAction, request.IncidentID.String(), door, map[string]any{
			"credit_id": request.CreditID.String(), "expected_excess": strings.TrimSpace(request.ExpectedExcess),
			"reason": door.Reason,
		}, gapReversalAuditAction)
		if err != nil {
			return err
		}
		var wallet, network, asset uuid.UUID
		if err := tx.Raw(`SELECT deposit_wallet_id, blockchain_id, chain_asset_id FROM deposit_gap_incidents WHERE id = ?`,
			request.IncidentID).Row().Scan(&wallet, &network, &asset); errors.Is(err, sql.ErrNoRows) {
			return ErrConsoleDoorNotFound
		} else if err != nil {
			return fmt.Errorf("find the alarm: %w", err)
		}
		// The comparison's lock first, as the credit door takes it; then the account before the gaps, as a confirmation
		// that posts the movement and supersedes the credit takes them.
		if err := depositrecon.LockWallet(tx, wallet); err != nil {
			return err
		}
		if err := tx.Exec(`SELECT 1 FROM ledger_accounts WHERE blockchain_id = ? AND chain_asset_id = ?
			FOR UPDATE`, network, asset).Error; err != nil {
			return fmt.Errorf("lock the asset's ledger account: %w", err)
		}
		var rows []gapRow
		if err := tx.Raw(`
			SELECT gap.id, gap.blockchain_id, gap.deposit_wallet_id, gap.chain_asset_id, gap.kind, gap.status,
			       trim_scale(gap.delta)::text AS delta, trim_scale(gap.ledger_balance)::text AS ledger_balance,
			       gap.posting_id,
			       gap.block_hash IS NULL OR EXISTS (
			           SELECT 1 FROM chain_blocks AS block
			            WHERE block.blockchain_id = gap.blockchain_id AND block.position = gap.position
			              AND block.block_hash = gap.block_hash AND block.status = 'canonical') AS canonical
			  FROM deposit_gap_incidents AS gap WHERE gap.id IN (?, ?)
			 ORDER BY gap.id
			   FOR UPDATE OF gap`, request.IncidentID, request.CreditID).Scan(&rows).Error; err != nil {
			return fmt.Errorf("lock the alarm and the credit: %w", err)
		}
		var alarm, credit *gapRow
		for index := range rows {
			if rows[index].ID == request.IncidentID {
				alarm = &rows[index]
			} else {
				credit = &rows[index]
			}
		}
		if alarm == nil || credit == nil {
			return ErrConsoleDoorNotFound
		}
		excess, err := ledger.ParseExactAmount(alarm.Delta)
		if err != nil {
			return fmt.Errorf("read the alarm: %w", err)
		}
		excess = excess.Abs()
		credited, err := ledger.ParseExactAmount(credit.Delta)
		if err != nil {
			return fmt.Errorf("read the credit: %w", err)
		}
		switch {
		case credit.Status == "superseded":
			return refuse(GapCreditNotCredited, "the credit of deposit gap %s was already taken back", credit.ID)
		case credit.Status != "credited" || credit.PostingID == nil:
			return refuse(GapCreditNotCredited, "deposit gap %s is %s, not credited", credit.ID, credit.Status)
		case alarm.Status != "open":
			return refuse(DepositGapNotOpen, "the alarm is %s: the chain and the ledger agree again", alarm.Status)
		case alarm.Kind != depositrecon.KindLedgerAboveChain:
			return refuse(GapCreditNotAlarm, "incident %s is a deposit gap: the chain holds more than the ledger",
				alarm.ID)
		case credit.DepositWalletID != alarm.DepositWalletID || credit.ChainAssetID != alarm.ChainAssetID:
			return refuse(GapCreditElsewhere, "the credit is of another address or asset than the alarm")
		case excess.Cmp(expected) != 0:
			return refuse(DepositGapChanged, "the ledger counts %s more than the chain now, not %s; review it again",
				excess, expected)
		case !alarm.Canonical:
			return refuse(DepositGapOrphaned, "the block the alarm was read at left the chain; wait for a new reading")
		}
		var now struct {
			Ledger               string  `gorm:"column:ledger"`
			UncountedSpend       *string `gorm:"column:uncounted_spend"`
			UncountedBeforeFloor string  `gorm:"column:uncounted_before_floor"`
			Settled              bool    `gorm:"column:settled"`
		}
		if err := tx.Raw(depositrecon.LedgerAtGapSQL, alarm.ID).Scan(&now).Error; err != nil {
			return fmt.Errorf("read the ledger at the alarm: %w", err)
		}
		counted, err := ledger.ParseExactAmount(now.Ledger)
		if err != nil {
			return fmt.Errorf("read the ledger at the alarm: %w", err)
		}
		beforeFloor, err := ledger.ParseExactAmount(now.UncountedBeforeFloor)
		if err != nil {
			return fmt.Errorf("read the address's life before its floor: %w", err)
		}
		seen, err := ledger.ParseExactAmount(alarm.LedgerBalance)
		switch {
		case !now.Settled:
			return refuse(DepositGapChanged, "the wallet's history is being walked, or a movement at or below the "+
				"alarm's block is still confirming; wait for the next comparison")
		case err != nil || counted.Cmp(seen) != 0:
			return refuse(DepositGapChanged, "the ledger counts %s at the alarm's block now, not %s; wait for the "+
				"next comparison", counted, alarm.LedgerBalance)
		// Money that left the address unrecorded raises the same alarm; a reversal would hide that it left.
		case now.UncountedSpend != nil:
			return refuse(DepositGapUncountedSpend, "transaction %s spent from the address and names no wallet, so "+
				"the ledger never debited it: a key outside this install signs for the address", *now.UncountedSpend)
		case beforeFloor.Coefficient().Sign() < 0:
			return refuse(DepositGapUncountedSpend, "before this install allocated the address, its movements that "+
				"name no wallet spent %s more than they brought in", beforeFloor.Abs())
		}
		lost, wrongAnswer, err := refuseHiddenLoss(tx, refuse, *alarm, *credit, excess, credited)
		if err != nil {
			return err
		}
		var offChain bool
		if err := tx.Raw(`SELECT `+outbound.PayoutOffChain("?", "?"), network, asset).
			Row().Scan(&offChain); err != nil {
			return fmt.Errorf("check the asset's payouts a reorg took: %w", err)
		}
		if offChain {
			return refuse(DepositGapPayoutOffChain, payoutOffChainMessage)
		}
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: gapReversalAuditAction, TargetType: "deposit_gap_incident",
			TargetID: credit.ID.String(), Before: map[string]any{"status": "credited"},
			After: map[string]any{"status": "superseded"},
			Metadata: map[string]any{
				"ledger_above_chain_incident_id": alarm.ID.String(), "amount": credited.String(),
				"blockchain_id": credit.NetworkID.String(), "deposit_wallet_id": credit.DepositWalletID.String(),
				"chain_asset_id": credit.ChainAssetID.String(), "ledger_balance": alarm.LedgerBalance,
				"excess": excess.String(), "lost": lost.String(),
				// deposit_gap_outflows reads it.
				"wrong_answer": wrongAnswer,
			},
		})
		if err != nil {
			return err
		}
		posting := uuid.New()
		if err := tx.Exec(`
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
				source_type, audit_event_id, reverses_posting_id, description, created_by, effective_at, created_at
			) SELECT ?, credit.ledger_account_id, credit.blockchain_id, credit.chain_asset_id, 'debit',
			         credit.amount, 'reversal', 'reversal', ?, credit.id, ?, ?, clock_timestamp(),
			         clock_timestamp()
			    FROM ledger_postings AS credit WHERE credit.id = ?`,
			posting, answer.AuditEventID, door.Reason, person, *credit.PostingID).Error; err != nil {
			return fmt.Errorf("reverse the gap credit: %w", err)
		}
		if err := tx.Exec(`
			UPDATE deposit_gap_incidents SET status = 'superseded', reversal_posting_id = ?
			 WHERE id = ? AND status = 'credited'`, posting, credit.ID).Error; err != nil {
			return fmt.Errorf("supersede the gap credit: %w", err)
		}
		if err := depositrecon.WriteCreditEvent(tx, credit.ID, depositrecon.CreditReversedEvent,
			depositrecon.ReversedByOperator, nil); err != nil {
			return err
		}
		reversed = ReversedGapCredit{CreditID: credit.ID, NetworkID: credit.NetworkID, Amount: credited.String(),
			PostingID: posting, DoorAnswer: answer}
		return nil
	})
	if err != nil {
		return ReversedGapCredit{}, err
	}
	return reversed, nil
}

// Taking back more than the excess less what left the address in no recorded transaction would hide that it left. The
// credit that is the whole excess, or each one where all in force are it together, comes back all the same, as nothing
// else undoes a node's wrong answers, unless another one fits what is left of the excess. Where nothing left, a credit
// beside the one that is the excess stays.
func refuseHiddenLoss(
	tx *gorm.DB, refuse func(code, format string, args ...any) error, alarm, credit gapRow,
	excess, credited ledger.ExactAmount,
) (lost ledger.ExactAmount, wrongAnswer bool, err error) {
	var every ledger.ExactAmount
	if err := tx.Raw(`SELECT lost::text, (SELECT sum(delta)::text FROM deposit_gap_incidents
			WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'credited')
		FROM deposit_gap_outflows WHERE deposit_gap_id = ? LIMIT 1`, credit.DepositWalletID, credit.ChainAssetID, alarm.ID).
		Row().Scan(&lost, &every); err != nil {
		return lost, false, fmt.Errorf("read what left the address unrecorded: %w", err)
	}
	rest, err := excess.Sub(lost)
	if err != nil {
		return lost, false, err
	}
	whole, left := credited.Cmp(excess) == 0 || every.Cmp(excess) == 0, !lost.IsZero()
	switch {
	case whole && !left, left && credited.Cmp(rest) <= 0:
		return lost, false, nil
	case left && !whole:
		return lost, false, refuse(GapCreditOtherAmount, "the credit is %s and the alarm counts %s above the chain, but "+
			"by the address's readings %s left it in no recorded transaction", credited, excess, lost)
	}
	var fits []struct {
		ID     uuid.UUID `gorm:"column:id"`
		Amount string    `gorm:"column:amount"`
	}
	if err := tx.Raw(`SELECT id, trim_scale(delta)::text AS amount FROM deposit_gap_incidents
		WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'credited'
		  AND (delta = ?::numeric OR ? AND delta < ?::numeric)
		ORDER BY delta DESC, closed_at LIMIT 1`, credit.DepositWalletID, credit.ChainAssetID,
		rest.String(), left, rest.String()).Scan(&fits).Error; err != nil {
		return lost, false, fmt.Errorf("find the credit that fits the alarm: %w", err)
	}
	switch {
	case len(fits) == 0:
		return lost, left, nil
	case left:
		return lost, false, refuse(GapCreditOtherAmount, "by the address's readings %s left it in no recorded transaction, "+
			"and taking back %s would hide that: reverse the credit of %s, of deposit gap %s", lost, credited, fits[0].Amount,
			fits[0].ID)
	}
	return lost, false, refuse(GapCreditOtherAmount, "the credit of deposit gap %s is exactly the %s the alarm counts above "+
		"the chain, this one is %s: reverse that one", fits[0].ID, excess, credited)
}
