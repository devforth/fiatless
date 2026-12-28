package repositories_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// What the console's page showed and which button was pressed: without an address, Release.
type heldPress struct {
	seen, address string
	// The console's audit row; its own fresh one when zero.
	event uuid.UUID
	// What that row records, where it is not the press itself.
	recorded string
}

// press records the person's decision as the console does and calls the door, which answers the payment's status.
func (f heldFixture) press(t *testing.T, hold uuid.UUID, press *heldPress) (string, error) {
	t.Helper()
	var to *repositories.HeldPaymentDestination
	action, after := "admin_console.held_payments.release", map[string]any{"status": press.seen, "reason": "finance checked"}
	if press.address != "" {
		to = &repositories.HeldPaymentDestination{Address: press.address}
		action, after["address"], after["tag"] = "admin_console.held_payments.send", press.address, nil
	}
	if press.recorded != "" {
		after["address"] = press.recorded
	}
	if press.event == uuid.Nil {
		press.event = testutil.ConsoleAuditEvent(t, f.DB, action, "payment_hold", hold.String(), after)
	}
	person, err := ops.HeldPaymentPerson(ops.HeldPaymentAnswerRequest{HoldID: hold, Status: press.seen, To: to,
		Operator: "operator:console", Reason: "finance checked", ConsoleAuditEventID: press.event})
	if err != nil {
		return "", err
	}
	held, err := f.store.AnswerHeldPayment(t.Context(), hold, to, "console", person)
	return held.Status, err
}

// Its status, address, and who sent it with what it is worth in USD.
func (f heldFixture) stands(t *testing.T, hold uuid.UUID, want string) {
	t.Helper()
	var got string
	if err := f.DB.Raw(`SELECT concat_ws(' ', status, destination_address, approved_by,
		CASE WHEN approved_by IS NOT NULL THEN trim_scale(usd_value) END) FROM payment_holds WHERE id = ?`,
		hold).Row().Scan(&got); err != nil || got != want {
		t.Fatalf("the held payment is %q (%v), want %q", got, err, want)
	}
}

// A person answers for the shop with one press, past the limits, and stays on the send and in the audit log. What the
// shop changed while the page was open refuses the press, and so does a console row of another decision, or a used one.
func TestAPersonAnswersForTheShopInTheConsole(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	first, second, third := f.held(t, "5000"), f.held(t, "5000"), f.held(t, "5")
	x1, x2 := freshDestination(1), freshDestination(2)
	changed := func(what string, hold uuid.UUID, press heldPress) {
		t.Helper()
		var conflict *repositories.ConflictError
		if status, err := f.press(t, hold, &press); !errors.As(err, &conflict) || conflict.Code != "resource_conflict" {
			t.Fatalf("%s answers %q (%v), want it refused as changed", what, status, err)
		}
	}
	for _, address := range []string{x1, x2} {
		if said, err := f.answer(t, first, address); err != nil || !strings.HasPrefix(said, "needs_approval ") {
			t.Fatalf("premise: the send answers %q (%v), want it past the limits", said, err)
		}
	}
	changed("a send to the address the shop changed", first, heldPress{seen: "needs_approval", address: x1})
	changed("a send of a payment seen before the shop's answer", first, heldPress{seen: "waiting", address: x2})
	changed("a release of a payment seen before the shop's answer", first, heldPress{seen: "waiting"})
	if status, err := f.press(t, first, &heldPress{seen: "needs_approval", address: x2, recorded: x1}); !errors.Is(err,
		ops.ErrInvalidConsoleDoor) {
		t.Fatalf("a send the console recorded to another address answers %q (%v), want refused", status, err)
	}
	f.stands(t, first, "needs_approval "+x2)

	if status, err := f.press(t, first, &heldPress{seen: "needs_approval", address: x2}); err != nil || status != "sending" {
		t.Fatalf("the approval answers %q (%v), want sending", status, err)
	}
	f.stands(t, first, "sending "+x2+" owner@example.test 5000")
	changed("a release of a payment on its way", first, heldPress{seen: "needs_approval"})

	if said, err := f.answer(t, second, x1); err != nil || !strings.HasPrefix(said, "needs_approval ") {
		t.Fatalf("premise: the second send answers %q (%v)", said, err)
	}
	for range 2 {
		if status, err := f.press(t, second, &heldPress{seen: "needs_approval"}); err != nil || status != "released" {
			t.Fatalf("a release answers %q (%v), want released", status, err)
		}
	}
	typed := heldPress{seen: "waiting", address: x1}
	if status, err := f.press(t, third, &typed); err != nil || status != "sending" {
		t.Fatalf("a send the shop never asked for answers %q (%v), want sending", status, err)
	}
	f.stands(t, third, "sending "+x1+" owner@example.test 5")
	// The send failed and the payment waits as the person saw it: the same console row sends nothing again.
	testutil.MustExec(t, f.DB, `UPDATE payment_holds SET status = 'waiting', destination_address = NULL, approved_by = NULL
		WHERE id = ?`, third)
	if status, err := f.press(t, third, &typed); !errors.Is(err, ops.ErrInvalidConsoleDoor) ||
		!strings.Contains(err.Error(), "already used") {
		t.Fatalf("a used console row answers %q (%v), want refused as used", status, err)
	}

	var told []string
	if err := f.DB.Raw(`SELECT concat_ws(' ', actor_id, action, before_state->>'status', after_state->>'status',
		       after_state->>'destination')
		  FROM audit_events WHERE action LIKE 'held_payment.%' AND actor_id = 'owner@example.test'
		 ORDER BY occurred_at, id`).Scan(&told).Error; err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(told, "\n"), strings.Join([]string{
		"owner@example.test held_payment.approve needs_approval sending " + x2,
		"owner@example.test held_payment.release needs_approval released",
		"owner@example.test held_payment.send waiting sending " + x1,
	}, "\n"); got != want {
		t.Fatalf("the audit log holds\n%s\nwant each answer once\n%s", got, want)
	}
	var events string
	if err := f.DB.Raw(`SELECT string_agg(payload->>'status', ' ' ORDER BY occurred_at) FROM outbox_events
		WHERE event_type = 'held_payment.updated' AND payload->>'held_payment_id' = ?::text`, second).
		Row().Scan(&events); err != nil || events != "needs_approval released" {
		t.Fatalf("the shop hears %q (%v) of the payment a person released, want its limit and one release", events, err)
	}
}

// While a recovery is open neither button answers.
func TestNoPersonAnswersDuringARecovery(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	hold := f.held(t, "5")
	testutil.OpenRecoveryHold(t, f.DB)
	for _, address := range []string{"", freshDestination(1)} {
		if status, err := f.press(t, hold, &heldPress{seen: "waiting", address: address}); !errors.Is(err,
			repositories.ErrServiceUnavailable) {
			t.Fatalf("a press with %q during a recovery answers %q (%v), want unavailable", address, status, err)
		}
	}
	f.stands(t, hold, "waiting")
}
