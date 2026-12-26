package ops

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One door on a record it may change, and the decision the console records before it calls.
type auditedDoor struct {
	db                 *gorm.DB
	action, targetType string
	target             uuid.UUID
	decision           map[string]any
	invalid            error
	call               func(event uuid.UUID) (DoorAnswer, error)
}

// TestClearHaltTakesThePersonFromTheConsolesOwnRow holds the shared rule whole; this holds what each door hands it: its
// own action, its record and every field of its decision.
func TestEachDoorTakesItsOwnConsoleRowOnce(t *testing.T) {
	for name, open := range map[string]func(t *testing.T) auditedDoor{
		"fail payout": func(t *testing.T) auditedDoor {
			db := testutilDB(t)
			network, asset := seedTronNetwork(t, db)
			payout := seedQueuedPayout(t, db, network, asset, 2*PayoutOverdueAfter)
			return auditedDoor{db, failPayoutConsoleAction, "withdrawal", payout,
				map[string]any{"reason": failPayoutReason}, ErrInvalidFailPayout,
				func(event uuid.UUID) (DoorAnswer, error) {
					failed, err := failPayoutAsRuntime(t, db, FailPayoutRequest{WithdrawalID: payout,
						Reason: failPayoutReason, Operator: "operator:console", ConsoleAuditEventID: event})
					return DoorAnswer{failed.AuditEventID, failed.ConsoleAuditEventID, failed.FailedBy, failed.FailedAt}, err
				}}
		},
		"skip unreadable": func(t *testing.T) auditedDoor {
			f := newUnreadableFixture(t)
			return auditedDoor{f.db, skipUnreadableConsoleAction, "blockchain", f.network,
				skipDecision(unreadBlock, unreadTx), ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					skipped, err := f.skip(t, unreadBlock, unreadTx, event)
					return skipped.DoorAnswer, err
				}}
		},
		"start over": func(t *testing.T) auditedDoor {
			f := newRebindFixture(t)
			return auditedDoor{f.db, rebindConsoleAction, "blockchain", f.network,
				map[string]any{"typed_name": startOverName, "reason": rebindReason}, ErrInvalidRebind,
				func(event uuid.UUID) (DoorAnswer, error) {
					rebound, err := f.rebind(t, startOverName, event, f.halt())
					return DoorAnswer{rebound.AuditEventID, rebound.ConsoleAuditEventID, rebound.By, rebound.At}, err
				}}
		},
		"resolve case": func(t *testing.T) auditedDoor {
			db := testutilDB(t)
			fixture := seedAttentionCase(t, db)
			return auditedDoor{db, resolveCaseConsoleAction, "outbound_reconciliation_case", fixture.CaseID,
				map[string]any{"outcome": CaseResolved, "code": "confirmed_on_chain", "reason": "the explorer shows it mined"},
				ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					resolved, err := ResolveCase(context.Background(), db, ResolveCaseRequest{CaseID: fixture.CaseID,
						Outcome: CaseResolved, Code: "confirmed_on_chain", Reason: "the explorer shows it mined",
						Operator: "operator:console", ConsoleAuditEventID: event})
					return DoorAnswer{resolved.AuditEventID, resolved.ConsoleAuditEventID, resolved.By, resolved.At}, err
				}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			door := open(t)
			row := func(action string, target uuid.UUID, decision map[string]any) uuid.UUID {
				return testutil.ConsoleAuditEvent(t, door.db, action, door.targetType, target.String(), decision)
			}
			refused := func(what string, event uuid.UUID, want string) {
				t.Helper()
				if _, err := door.call(event); !errors.Is(err, door.invalid) || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s = %v, want a refusal saying %q", what, err, want)
				}
			}
			refused("a row of another door", row(clearHaltConsoleAction, door.target, door.decision), "is not ")
			refused("a row of another record", row(door.action, uuid.New(), door.decision), "records another decision")
			for field := range door.decision {
				other := maps.Clone(door.decision)
				other[field] = "another"
				refused("a row with another "+field, row(door.action, door.target, other), "records another decision")
			}

			event := row(door.action, door.target, door.decision)
			took, err := door.call(event)
			if err != nil || took.By != "owner@example.test" || took.ConsoleAuditEventID != event {
				t.Fatalf("the door on its own row = %+v, %v; want the person the row names", took, err)
			}
			var audit string
			if err := door.db.Raw(`SELECT actor_id || ' ' || (metadata ->> 'api_key') || ' ' ||
				(metadata ->> 'console_audit_event_id') FROM audit_events WHERE id = ?`, took.AuditEventID).
				Row().Scan(&audit); err != nil || audit != "owner@example.test operator:console "+event.String() {
				t.Fatalf("the door's audit row names %q (%v), want the person, the key and the console's row", audit, err)
			}
			refused("the same row again", event, "was already used")
		})
	}
}

func TestThePayoutDoorNamesAnUnknownPayout(t *testing.T) {
	if _, err := failPayoutAsRuntime(t, testutilDB(t), cliFailPayout(uuid.New())); !errors.Is(err, ErrFailPayoutNotFound) {
		t.Fatalf("door on an unknown payout = %v, want %v", err, ErrFailPayoutNotFound)
	}
}
