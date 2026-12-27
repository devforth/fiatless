package ops

import (
	"context"
	"fmt"
	"io"
	"time"

	"gorm.io/gorm"
)

// Hold sends: payouts queue but no lane claims one (a planned backup); releasing ends it.

const (
	PayoutSendsAlreadyHeld = "payout_sends_already_held"
	PayoutSendsNotHeld     = "payout_sends_not_held"

	payoutSendsConsoleAction = "admin_console.payouts.hold"
)

type PayoutSendHoldRequest struct {
	Held bool
	ConsoleDoor
}

// The hold as the console reads it, and after a change: queued and signing count the payouts it found.
type PayoutSends struct {
	Held   bool       `json:"held"`
	Reason *string    `json:"reason"`
	By     *string    `json:"by"`
	At     *time.Time `json:"at"`
	// A signing payout finishes its send under a hold.
	Queued  int64 `json:"queued"`
	Signing int64 `json:"signing"`
}

const payoutSendsSQL = `
	SELECT hold.singleton IS NOT NULL AS held, hold.hold_reason AS reason, hold.held_by AS by, hold.held_at AS at,
	       (SELECT count(*) FROM withdrawals WHERE status = 'queued') AS queued,
	       (SELECT count(*) FROM withdrawals WHERE status = 'signing') AS signing
	  FROM (SELECT 1) AS one LEFT JOIN payout_send_holds AS hold ON true`

func ReadPayoutSends(ctx context.Context, db *gorm.DB) (PayoutSends, error) {
	var sends PayoutSends
	if err := db.WithContext(ctx).Raw(payoutSendsSQL).Scan(&sends).Error; err != nil {
		return PayoutSends{}, fmt.Errorf("read the hold on payout sends: %w", err)
	}
	if sends.At != nil {
		at := sends.At.UTC()
		sends.At = &at
	}
	return sends, nil
}

// Holds or releases every payout send, on every network: sweeps, gas top-ups and Bitcoin's consolidations wait too.
func SetPayoutSends(ctx context.Context, db *gorm.DB, request PayoutSendHoldRequest) (PayoutSends, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return PayoutSends{}, err
	}
	if db == nil {
		return PayoutSends{}, fmt.Errorf("%w: a database is required", ErrInvalidConsoleDoor)
	}
	action, verb := "payout_sends.released", "DELETE FROM payout_send_holds RETURNING held_by"
	if request.Held {
		action, verb = "payout_sends.held", `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
			VALUES (?, ?, ?) ON CONFLICT (singleton) DO NOTHING RETURNING held_by`
	}
	var sends PayoutSends
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One row, one key: two presses take turns.
		if err := tx.Exec(`LOCK TABLE payout_send_holds IN SHARE ROW EXCLUSIVE MODE`).Error; err != nil {
			return fmt.Errorf("lock the hold on payout sends: %w", err)
		}
		person, err := ConsoleDoorActor(tx, payoutSendsConsoleAction, "every network", door,
			map[string]any{"held": request.Held, "reason": door.Reason}, action)
		if err != nil {
			return err
		}
		before, err := ReadPayoutSends(ctx, tx)
		if err != nil {
			return err
		}
		switch {
		case request.Held && before.Held:
			return &DoorRefusal{Code: PayoutSendsAlreadyHeld, Message: fmt.Sprintf(
				"payout sends are held since %s by %s (%s)", stamp(*before.At), *before.By, *before.Reason)}
		case !request.Held && !before.Held:
			return &DoorRefusal{Code: PayoutSendsNotHeld, Message: "payout sends are not held"}
		}
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: action, TargetType: "payout_sends", TargetID: "every network",
			Before: map[string]any{"held": before.Held}, After: map[string]any{"held": request.Held},
		})
		if err != nil {
			return err
		}
		arguments := []any{}
		if request.Held {
			arguments = []any{person, door.Reason, answer.AuditEventID}
		}
		var changed []string
		if err := tx.Raw(verb, arguments...).Scan(&changed).Error; err != nil {
			return fmt.Errorf("change the hold on payout sends: %w", err)
		}
		if len(changed) != 1 {
			return fmt.Errorf("the hold on payout sends changed while it was set: %d rows", len(changed))
		}
		sends, err = ReadPayoutSends(ctx, tx)
		return err
	})
	if err != nil {
		return PayoutSends{}, err
	}
	return sends, nil
}

// Names the hold, if any: a backup taken under it restores with it, so it outlives that restore's recovery.
func printPayoutSendHold(db *gorm.DB, out io.Writer) (bool, error) {
	sends, err := ReadPayoutSends(context.Background(), db)
	if err != nil || !sends.Held {
		return false, err
	}
	fmt.Fprintf(out, "Payout sends are held since %s by %s (%s): no payout, sweep or gas top-up goes out until the "+
		"hold is released on the console's Payouts page.\n", stamp(*sends.At), *sends.By, *sends.Reason)
	return true, nil
}
