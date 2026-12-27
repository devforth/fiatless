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
				map[string]any{"reason": failPayoutReason, "checked_not_paid": true, "not_paid_by": []string{}},
				ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					failed, err := failPayoutAsRuntime(t, db, FailPayoutRequest{WithdrawalID: payout, CheckedNotPaid: true,
						ConsoleDoor: ConsoleDoor{"operator:console", failPayoutReason, event}})
					return failed.DoorAnswer, err
				}}
		},
		"paid by": func(t *testing.T) auditedDoor {
			f := newRecoveryFixture(t)
			f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
			return auditedDoor{f.db, paidByConsoleAction, "withdrawal", f.payout,
				map[string]any{"reason": "sent by hand", "transaction": paidHash}, ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					paid, err := asRuntime(t, f.db, func(runtime *gorm.DB) (PaidPayout, error) {
						return PayoutPaidBy(context.Background(), runtime, PaidByRequest{WithdrawalID: f.payout,
							TxHash: paidHash, ConsoleDoor: ConsoleDoor{"operator:console", "sent by hand", event}})
					})
					return paid.DoorAnswer, err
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
		"resume history": func(t *testing.T) auditedDoor {
			db := testutilDB(t)
			wallet := seedHistoryOpsWallet(t, db, seedHistoryOpsNetwork(t, db), "failed")
			return auditedDoor{db, resumeHistoryConsoleAction, "wallet", wallet,
				map[string]any{"reason": "the node is back"}, ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					resumed, err := asRuntime(t, db, func(runtime *gorm.DB) (ResumedHistory, error) {
						return ResumeWalletHistory(context.Background(), runtime, ResumeHistoryRequest{WalletID: wallet,
							ConsoleDoor: ConsoleDoor{"operator:console", "the node is back", event}})
					})
					return resumed.DoorAnswer, err
				}}
		},
		"raise deposit index": func(t *testing.T) auditedDoor {
			db := testutilDB(t)
			network := seedSeedNetwork(t, db, "Ethereum SEPOLIA", "11155111",
				"0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", 5)
			return auditedDoor{db, raiseIndexConsoleAction, "blockchain", network,
				map[string]any{"reason": "the old log", "index": 7}, ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					raised, err := asRuntime(t, db, func(runtime *gorm.DB) (RaisedDepositIndex, error) {
						return RaiseDepositIndex(context.Background(), runtime, RaiseDepositIndexRequest{NetworkID: network,
							Index: 7, ConsoleDoor: ConsoleDoor{"operator:console", "the old log", event}})
					})
					return raised.DoorAnswer, err
				}}
		},
		"reverse gap credit": func(t *testing.T) auditedDoor {
			f := seedDepositGap(t)
			alarm := f.creditDecodedAgain(t)
			return auditedDoor{f.db, gapReversalConsoleAction, "deposit_gap_incident", alarm,
				map[string]any{"reason": reversalReason, "credit_id": f.incident.String(), "expected_excess": "3"},
				ErrInvalidConsoleDoor,
				func(event uuid.UUID) (DoorAnswer, error) {
					reversed, err := asRuntime(t, f.db, func(runtime *gorm.DB) (ReversedGapCredit, error) {
						return ReverseGapCredit(context.Background(), runtime, ReverseGapCreditRequest{IncidentID: alarm,
							CreditID: f.incident, ExpectedExcess: "3",
							ConsoleDoor: ConsoleDoor{"operator:console", reversalReason, event}})
					})
					return reversed.DoorAnswer, err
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

func TestTheButtonsNameAnUnknownPayout(t *testing.T) {
	db := testutilDB(t)
	if _, err := failPayoutAsRuntime(t, db, failRequest(t, db, uuid.New())); !errors.Is(err, ErrConsoleDoorNotFound) {
		t.Fatalf("It was not paid, on an unknown payout = %v, want %v", err, ErrConsoleDoorNotFound)
	}
	if _, err := paidByAsRuntime(t, db, uuid.New(), paidHash); !errors.Is(err, ErrConsoleDoorNotFound) {
		t.Fatalf("This transaction paid it, on an unknown payout = %v, want %v", err, ErrConsoleDoorNotFound)
	}
}
