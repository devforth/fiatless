package ops

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// hold-payout-sends: payouts queue but no lane claims one (a planned backup); release-payout-sends ends it.

const (
	PayoutSendsAlreadyHeld = "payout_sends_already_held"
	PayoutSendsNotHeld     = "payout_sends_not_held"
)

type PayoutSendHoldRequest struct {
	Operator string
	Reason   string
}

type PayoutSendHold struct {
	HeldBy string    `gorm:"column:held_by"`
	Reason string    `gorm:"column:hold_reason"`
	HeldAt time.Time `gorm:"column:held_at"`
	// Payouts queued or claimed when the door ran: a claimed one finishes its send.
	Queued       int64     `gorm:"column:queued"`
	Claimed      int64     `gorm:"column:claimed"`
	AuditEventID uuid.UUID `gorm:"column:audit_event_id"`
}

const payoutSendHoldSQL = `
	SELECT hold.held_by, hold.hold_reason, hold.held_at, hold.audit_event_id,
	       (SELECT count(*) FROM withdrawals WHERE status = 'queued') AS queued,
	       (SELECT count(*) FROM withdrawals WHERE status = 'signing') AS claimed
	  FROM payout_send_holds AS hold`

func payoutSendDoor(
	ctx context.Context, db *gorm.DB, request PayoutSendHoldRequest, held bool,
) (PayoutSendHold, error) {
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return PayoutSendHold{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return PayoutSendHold{}, err
	}
	if db == nil {
		return PayoutSendHold{}, ErrInvalidRecovery
	}
	action, verb := "payout_sends.released", "DELETE FROM payout_send_holds RETURNING held_by"
	if held {
		action, verb = "payout_sends.held", `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
			VALUES (?, ?, ?) ON CONFLICT (singleton) DO NOTHING RETURNING held_by`
	}
	var hold PayoutSendHold
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: action, TargetType: "payout_sends", TargetID: "every network",
			Metadata: map[string]any{"reason": request.Reason},
		})
		if err != nil {
			return err
		}
		var changed []string
		arguments := []any{}
		if held {
			arguments = []any{operator, request.Reason, auditID}
		}
		if err := tx.Raw(verb, arguments...).Scan(&changed).Error; err != nil {
			return fmt.Errorf("change the hold on payout sends: %w", err)
		}
		var holds []PayoutSendHold
		if err := tx.Raw(payoutSendHoldSQL).Scan(&holds).Error; err != nil {
			return fmt.Errorf("read the hold on payout sends: %w", err)
		}
		switch {
		case len(changed) == 0 && held:
			return &RecoveryRefusal{Code: PayoutSendsAlreadyHeld, Message: fmt.Sprintf(
				"payout sends are held since %s by %s (%s); release-payout-sends ends that hold", stamp(holds[0].HeldAt),
				holds[0].HeldBy, holds[0].Reason)}
		case len(changed) == 0:
			return &RecoveryRefusal{Code: PayoutSendsNotHeld, Message: "payout sends are not held; " +
				"hold-payout-sends holds them"}
		case held:
			hold = holds[0]
		default:
			hold = PayoutSendHold{HeldBy: changed[0], AuditEventID: auditID}
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE status = 'queued'`).Scan(&hold.Queued).Error; err != nil {
				return fmt.Errorf("count the queued payouts: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return PayoutSendHold{}, err
	}
	return hold, nil
}

// Names the hold, if any: a backup taken under it restores with it, so it outlives that restore's recovery.
func printPayoutSendHold(db *gorm.DB, out io.Writer) (bool, error) {
	var holds []PayoutSendHold
	if err := db.Raw(payoutSendHoldSQL).Scan(&holds).Error; err != nil {
		return false, fmt.Errorf("read the hold on payout sends: %w", err)
	}
	for _, held := range holds {
		fmt.Fprintf(out, "Payout sends are held since %s by %s (%s): no lane claims a payout until "+
			"release-payout-sends.\n", stamp(held.HeldAt), held.HeldBy, held.Reason)
	}
	return len(holds) > 0, nil
}

func HoldPayoutSends(ctx context.Context, db *gorm.DB, request PayoutSendHoldRequest) (PayoutSendHold, error) {
	return payoutSendDoor(ctx, db, request, true)
}

func ReleasePayoutSends(ctx context.Context, db *gorm.DB, request PayoutSendHoldRequest) (PayoutSendHold, error) {
	return payoutSendDoor(ctx, db, request, false)
}

func runPayoutSendHold(ctx context.Context, db *gorm.DB, output io.Writer, args []string, held bool) error {
	name := map[bool]string{true: "hold-payout-sends", false: "release-payout-sends"}[held]
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(output)
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	hold, err := payoutSendDoor(ctx, db, PayoutSendHoldRequest{Operator: *operator, Reason: *reason}, held)
	if err != nil {
		return err
	}
	if held {
		fmt.Fprintf(output, `payout sends are held from %s
  audit event: %s

No lane claims a payout until release-payout-sends; requests still queue (%d
queued now). A payout already claimed (%d) finishes its send: wait until none is
claimed before the backup. Sweeps keep their own switches.
`, stamp(hold.HeldAt), hold.AuditEventID, hold.Queued, hold.Claimed)
		return nil
	}
	fmt.Fprintf(output, `payout sends are released (they were held by %s)
  audit event: %s

Each lane claims the %d queued payouts on its next tick.
`, hold.HeldBy, hold.AuditEventID, hold.Queued)
	return nil
}
