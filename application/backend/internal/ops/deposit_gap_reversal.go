package ops

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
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
)

type ReverseGapCreditRequest struct {
	// The open ledger_above_chain incident, and the credited gap it counts again.
	IncidentID, CreditID uuid.UUID
	// What the alarm counts above the chain, as reviewed.
	Amount           string
	Operator, Reason string
}

type ReversedGapCredit struct {
	IncidentID, CreditID, NetworkID, DepositWalletID, ChainAssetID uuid.UUID
	// The credit's own, whatever the alarm counts.
	Amount                  string
	PostingID, AuditEventID uuid.UUID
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
	ReversalID      *uuid.UUID `gorm:"column:reversal_posting_id"`
	Canonical       bool       `gorm:"column:canonical"`
}

// A gap credit a decoder later recorded again, which named no transaction or another, is reversed whole, under the
// credit door's guards: when the ledger's excess at the address is exactly that credit, or when what the ledger took in
// since the newest credit covers the credit, or the excess and no other credit is exactly that, as one credit can cover
// several payments and one alarm count several credits. The next comparison closes the alarm, or reads what is left. A
// repeat returns the first reversal and writes nothing (reversed false).
func ReverseGapCredit(
	ctx context.Context, db *gorm.DB, request ReverseGapCreditRequest,
) (result ReversedGapCredit, reversed bool, err error) {
	reason := strings.TrimSpace(request.Reason)
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return ReversedGapCredit{}, false, err
	}
	if err := terminalReason(reason); err != nil {
		return ReversedGapCredit{}, false, err
	}
	amount, err := ledger.ParseExactAmount(strings.TrimSpace(request.Amount))
	if err != nil || amount.Coefficient().Sign() <= 0 {
		return ReversedGapCredit{}, false, fmt.Errorf("%w: -amount must be a positive exact amount",
			ErrInvalidDepositGapCredit)
	}
	if db == nil || request.IncidentID == uuid.Nil || request.CreditID == uuid.Nil ||
		request.IncidentID == request.CreditID {
		return ReversedGapCredit{}, false, fmt.Errorf("%w: the alarm and the credit it counts again are required",
			ErrInvalidDepositGapCredit)
	}
	refuse := func(code, format string, args ...any) error {
		return &DepositGapRefusal{Code: code, Message: fmt.Sprintf(format, args...) + "; nothing was reversed " +
			"(https://fiatless.devforth.io/operate/alerts/deposits#ledgerabovechain)"}
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var wallet, network, asset uuid.UUID
		if err := tx.Raw(`SELECT deposit_wallet_id, blockchain_id, chain_asset_id FROM deposit_gap_incidents WHERE id = ?`,
			request.IncidentID).Row().Scan(&wallet, &network, &asset); errors.Is(err, sql.ErrNoRows) {
			return ErrDepositGapNotFound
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
			       gap.posting_id, gap.reversal_posting_id,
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
			return ErrDepositGapNotFound
		}
		excess, err := ledger.ParseExactAmount(alarm.Delta)
		if err != nil {
			return fmt.Errorf("read the alarm: %w", err)
		}
		credited, err := ledger.ParseExactAmount(credit.Delta)
		if err != nil {
			return fmt.Errorf("read the credit: %w", err)
		}
		switch {
		case credit.Status == "superseded" && credit.ReversalID != nil:
			result, err = reversalOf(tx, *credit, alarm.ID)
			return err
		case credit.Status != "credited" || credit.PostingID == nil:
			return refuse(GapCreditNotCredited, "deposit gap %s is %s, not credited", credit.ID, credit.Status)
		case alarm.Status != "open":
			return refuse(DepositGapNotOpen, "the alarm is %s: the chain and the ledger agree again", alarm.Status)
		case alarm.Kind != depositrecon.KindLedgerAboveChain:
			return refuse(GapCreditNotAlarm, "incident %s is a deposit gap: the chain holds more than the ledger",
				alarm.ID)
		case credit.DepositWalletID != alarm.DepositWalletID || credit.ChainAssetID != alarm.ChainAssetID:
			return refuse(GapCreditElsewhere, "the credit is of another address or asset than the alarm")
		case excess.Abs().Cmp(amount) != 0:
			return refuse(DepositGapChanged, "the ledger counts %s more than the chain now, not %s; review it again",
				excess.Abs(), amount)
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
		if credited.Cmp(amount) != 0 {
			var explained ledger.ExactAmount
			if err := tx.Raw(depositrecon.SinceCreditSQL, wallet, asset).Row().Scan(&explained); err != nil {
				return fmt.Errorf("read what the ledger took in since the newest credit: %w", err)
			}
			if amount.Cmp(explained) <= 0 {
				var exact []uuid.UUID
				if err := tx.Raw(`SELECT id FROM deposit_gap_incidents WHERE deposit_wallet_id = ? AND chain_asset_id = ?
					AND status = 'credited' AND delta = ?::numeric LIMIT 1`, wallet, asset, amount.String()).
					Scan(&exact).Error; err != nil {
					return fmt.Errorf("find the credit that is the alarm: %w", err)
				}
				if len(exact) != 0 {
					return refuse(GapCreditOtherAmount, "the credit of deposit gap %s is exactly the %s the alarm counts "+
						"above the chain, this one is %s: reverse that one", exact[0], amount, credited)
				}
			} else if credited.Cmp(explained) > 0 {
				// The excess above it left the address unrecorded, and taking back a credit above it would hide that.
				return refuse(GapCreditOtherAmount, "the credit is %s and the alarm counts %s above the chain, but since the "+
					"address's newest credit the ledger took in only %s at or below its block, less the credits taken back: "+
					"money may have left the address", credited, amount, explained)
			}
		}
		var offChain bool
		if err := tx.Raw(`SELECT `+outbound.PayoutOffChain("?", "?"), network, asset).
			Row().Scan(&offChain); err != nil {
			return fmt.Errorf("check the asset's payouts a reorg took: %w", err)
		}
		if offChain {
			return refuse(DepositGapPayoutOffChain, payoutOffChainMessage)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "deposit_gap.credit_reversed", TargetType: "deposit_gap_incident",
			TargetID: credit.ID.String(), Before: map[string]any{"status": "credited"},
			After: map[string]any{"status": "superseded"},
			Metadata: map[string]any{
				"reason": reason, "ledger_above_chain_incident_id": alarm.ID.String(), "amount": credited.String(),
				"blockchain_id": credit.NetworkID.String(), "deposit_wallet_id": credit.DepositWalletID.String(),
				"chain_asset_id": credit.ChainAssetID.String(), "ledger_balance": alarm.LedgerBalance,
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
			posting, auditID, reason, operator, *credit.PostingID).Error; err != nil {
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
		result, reversed = ReversedGapCredit{
			IncidentID: alarm.ID, CreditID: credit.ID, NetworkID: credit.NetworkID,
			DepositWalletID: credit.DepositWalletID, ChainAssetID: credit.ChainAssetID, Amount: credited.String(),
			PostingID: posting, AuditEventID: auditID,
		}, true
		return nil
	})
	if err != nil {
		return ReversedGapCredit{}, false, err
	}
	return result, reversed, nil
}

// The reversal a superseded credit already has.
func reversalOf(tx *gorm.DB, credit gapRow, alarm uuid.UUID) (ReversedGapCredit, error) {
	result := ReversedGapCredit{
		IncidentID: alarm, CreditID: credit.ID, NetworkID: credit.NetworkID, DepositWalletID: credit.DepositWalletID,
		ChainAssetID: credit.ChainAssetID, Amount: credit.Delta, PostingID: *credit.ReversalID,
	}
	if err := tx.Raw(`SELECT audit_event_id FROM ledger_postings WHERE id = ?`, *credit.ReversalID).
		Row().Scan(&result.AuditEventID); err != nil {
		return ReversedGapCredit{}, fmt.Errorf("read the credit's reversal: %w", err)
	}
	return result, nil
}

func runReverseGapCredit(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("reverse-gap-credit", flag.ContinueOnError)
	set.SetOutput(output)
	incident := set.String("incident", "", "the open ledger_above_chain incident")
	credit := set.String("credit", "", "the credited deposit gap it counts again")
	amount := set.String("amount", "", "what the alarm counts above the chain")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what was checked, and what it showed")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	alarmID, err := uuid.Parse(*incident)
	if err != nil {
		return fmt.Errorf("-incident must be a deposit gap incident uuid: %w", err)
	}
	creditID, err := uuid.Parse(*credit)
	if err != nil {
		return fmt.Errorf("-credit must be a deposit gap incident uuid: %w", err)
	}
	done, reversed, err := ReverseGapCredit(ctx, db, ReverseGapCreditRequest{
		IncidentID: alarmID, CreditID: creditID, Amount: *amount, Operator: *operator, Reason: *reason})
	if err != nil {
		return err
	}
	if !reversed {
		fmt.Fprintf(output, "the credit of deposit gap %s was already reversed; nothing changed (audit event %s)\n",
			done.CreditID, done.AuditEventID)
		return nil
	}
	fmt.Fprintf(output, `reversed the credit of deposit gap %s (chain %s)
  amount:      %s
  alarm:       %s
  reversal:    %s
  audit event: %s

The ledger counts the money once, as the chain movement a decoder recorded. The
next comparison closes the alarm. If the credit covered more than was recorded, it
opens a deposit gap for the rest; if the alarm stays, another credit is counted again
or money left the address. The merchant is sent wallet.deposit_credit_reversed, which
undoes the earlier wallet.deposit_credited; transaction.confirmed stays the deposit.
`, done.CreditID, done.NetworkID, done.Amount, done.IncidentID, done.PostingID, done.AuditEventID)
	return nil
}
