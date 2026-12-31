package ops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	approvalDecisionReason = "finance confirmed the customer by phone"
	heldReason             = "over the 10,000 USD hourly limit (12,000 USD in the last hour)"
)

// A payout of the network's native asset that the approval held.
func seedHeldPayout(t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
			status, next_attempt_at, approval_reason, usd_value, requested_by, external_id
		) VALUES (?, ?, ?, 12000, 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio', 'normal',
		          'needs_approval', NULL, ?, 12000, 'approval-test', gen_random_uuid()::text)`,
		id, blockchainID, assetID, heldReason)
	return id
}

// The row the console writes as fiatless_admin before it calls; an aged one as the owner, whose clock it may set.
func approvalConsoleRow(t *testing.T, db *gorm.DB, action, target string, after map[string]any, age time.Duration) uuid.UUID {
	t.Helper()
	recorded, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	id, targetType := uuid.New(), "withdrawal"
	if action == payoutApprovalConsoleAction {
		targetType = "payout_approval"
	}
	insert := func(writer *gorm.DB) {
		testutil.MustExec(t, writer, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', ?, ?, ?, ?::jsonb,
			        clock_timestamp() - make_interval(secs => ?))`,
			id, action, targetType, target, string(recorded), age.Seconds())
	}
	if age != 0 {
		insert(db)
	} else {
		testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, insert)
	}
	return id
}

func decideAsRuntime(t *testing.T, db *gorm.DB, request PayoutDecisionRequest) (PayoutDecision, error) {
	t.Helper()
	var (
		decided PayoutDecision
		err     error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		decided, err = DecidePayout(context.Background(), runtime, request)
	})
	return decided, err
}

func requireApprovalRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *DoorRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("door = %v, want the %s refusal", err, code)
	}
}

// status, failure, approver, the payout's events and the door's audit rows.
func heldPayoutState(t *testing.T, db *gorm.DB, id uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT w.status || '/' || COALESCE(w.failure_code, '-') || '/' || COALESCE(w.approved_by, '-') || '/' ||
		       (w.approved_at IS NOT NULL)::text || '/' || (w.next_attempt_at IS NOT NULL)::text ||
		       ' events=' || COALESCE((SELECT string_agg(event.event_type || ':' ||
		                                                  COALESCE(event.payload ->> 'approval_reason', '-'), ','
		                                                  ORDER BY event.created_at)
		                                FROM outbox_events AS event WHERE event.aggregate_id = w.id::text), '') ||
		       ' audits=' || COALESCE((SELECT string_agg(audit.action, ',' ORDER BY audit.occurred_at)
		                                FROM audit_events AS audit
		                               WHERE audit.target_id = w.id::text AND audit.actor_type = 'admin_user'
		                                 AND audit.action NOT LIKE 'admin_console.%'), '')
		  FROM withdrawals AS w WHERE w.id = ?`, id).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// Approving queues the held payout for its lane and keeps the person who did it; the console's row must record this
// very decision, fresh.
func TestApprovingQueuesAHeldPayoutAndKeepsWhoApprovedIt(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedHeldPayout(t, db, network, asset)
	reason := map[string]any{"reason": approvalDecisionReason}
	viaConsole := func(event uuid.UUID) PayoutDecisionRequest {
		return PayoutDecisionRequest{WithdrawalID: payout, Approve: true, Reason: approvalDecisionReason,
			Operator: "operator:console", ConsoleAuditEventID: event}
	}
	for name, tc := range map[string]struct {
		event uuid.UUID
		want  string
	}{
		"no such row":     {uuid.New(), "does not exist"},
		"a rejection":     {approvalConsoleRow(t, db, rejectPayoutConsoleAction, payout.String(), reason, 0), "is not this console decision"},
		"another payout":  {approvalConsoleRow(t, db, approvePayoutConsoleAction, uuid.NewString(), reason, 0), "records another decision"},
		"another reason":  {approvalConsoleRow(t, db, approvePayoutConsoleAction, payout.String(), map[string]any{"reason": "x"}, 0), "records another decision"},
		"an earlier time": {approvalConsoleRow(t, db, approvePayoutConsoleAction, payout.String(), reason, 10*time.Minute), "not from the last few minutes"},
	} {
		if _, err := decideAsRuntime(t, db, viaConsole(tc.event)); !errors.Is(err, ErrInvalidPayoutApproval) ||
			!strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: door = %v, want refused: %s", name, err, tc.want)
		}
	}
	if got := heldPayoutState(t, db, payout); got != "needs_approval/-/-/false/false events=payout.needs_approval:"+
		heldReason+" audits=" {
		t.Fatalf("refused calls left the payout %s", got)
	}

	event := approvalConsoleRow(t, db, approvePayoutConsoleAction, payout.String(), reason, 0)
	decided, err := decideAsRuntime(t, db, viaConsole(event))
	if err != nil || decided.By != "owner@example.test" || decided.Status != "queued" ||
		decided.ConsoleAuditEventID != event || decided.At.IsZero() {
		t.Fatalf("the approval = %+v, %v; want queued by the person the console's row names", decided, err)
	}
	// The merchant learns it was approved from payout.queued, which keeps why it waited.
	want := "queued/-/owner@example.test/true/true events=payout.needs_approval:" + heldReason +
		",payout.queued:" + heldReason + " audits=withdrawal.approved"
	if got := heldPayoutState(t, db, payout); got != want {
		t.Fatalf("the approved payout reads %s, want %s", got, want)
	}
	// The payout's status refuses a repeat by its own code, on a fresh console row and on the first one's alike.
	again := approvalConsoleRow(t, db, approvePayoutConsoleAction, payout.String(), reason, 0)
	for _, console := range []uuid.UUID{again, event} {
		_, err = decideAsRuntime(t, db, viaConsole(console))
		requireApprovalRefusal(t, err, PayoutNotAwaitingApproval)
	}
}

// Rejecting fails the held payout with rejected_by_operator and changes nothing else. The merchant is not told that
// nothing was sent: a lost database may have sent a payout a restore put back to approval.
func TestRejectingFailsAHeldPayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedHeldPayout(t, db, network, asset)
	queued := seedQueuedPayout(t, db, network, asset, 0)
	reason := map[string]any{"reason": approvalDecisionReason, "not_paid_by": []string{}}
	reject := func(id uuid.UUID) (PayoutDecision, error) {
		event := approvalConsoleRow(t, db, rejectPayoutConsoleAction, id.String(), reason, 0)
		return decideAsRuntime(t, db, PayoutDecisionRequest{WithdrawalID: id, Reason: approvalDecisionReason,
			Operator: "operator:console", ConsoleAuditEventID: event})
	}
	_, err := reject(queued)
	requireApprovalRefusal(t, err, PayoutNotAwaitingApproval)
	if _, err := reject(uuid.New()); !errors.Is(err, ErrPayoutApprovalNotFound) {
		t.Fatalf("an unknown payout: %v", err)
	}

	decided, err := reject(payout)
	if err != nil || decided.Status != "failed" || decided.By != "owner@example.test" {
		t.Fatalf("the rejection = %+v, %v", decided, err)
	}
	want := "failed/" + RejectedByOperatorCode + "/-/false/false events=payout.needs_approval:" + heldReason +
		",payout.failed:" + heldReason + " audits=withdrawal.rejected"
	if got := heldPayoutState(t, db, payout); got != want {
		t.Fatalf("the rejected payout reads %s, want %s", got, want)
	}
	var told string
	if err := db.Raw(`SELECT failure_message FROM withdrawals WHERE id = ?`, payout).Scan(&told).Error; err != nil ||
		told != "An operator rejected this payout while it waited for approval." {
		t.Fatalf("the merchant is told %q (%v)", told, err)
	}
}

// A restored payout signed once and its window closed long ago. While the scanner cannot read the network nothing proves
// that, so Reject says it may still land.
func TestARestoredPayoutIsRejectedOnlyOnceWhatItSignedIsProvenDead(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	payout := f.awaitingApproval(t, "7")
	f.signed(t, payout, strings.Repeat("d", 64))
	testutil.BuryCheckpointBlock(t, f.db, f.network, "live:tron:canonical:v1", 70)
	testutil.MustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() + interval '1 hour' WHERE blockchain_id = ?`,
		f.network)
	scannerError := func(code any) {
		testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = ? WHERE blockchain_id = ?`, code, f.network)
	}
	scannerError("node_request_failed")
	_, err := f.reject(t, payout)
	requireApprovalRefusal(t, err, PayoutSendMayLand)
	scannerError(nil)
	if _, err := f.reject(t, payout); err != nil {
		t.Fatalf("Reject once the scanner reads again: %v", err)
	}
}

// A restored database may not show an approval the lost one made: neither door decides while its recovery is open.
func TestNoPayoutIsDecidedWhileARecoveryIsOpen(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network, asset := seedTronNetwork(t, db)
	payout := seedHeldPayout(t, db, network, asset)
	opened, hold := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:bob', 'recovery.opened', 'recovery_hold', ?, '{}', now())`, opened, hold.String())
	testutil.MustExec(t, db, `
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, 'declared', now() - interval '1 minute', 'cli:bob', 'a restore', ?)`, hold, opened)
	for _, approve := range []bool{true, false} {
		action, after := rejectPayoutConsoleAction, map[string]any{"reason": approvalDecisionReason, "not_paid_by": []string{}}
		if approve {
			action, after = approvePayoutConsoleAction, map[string]any{"reason": approvalDecisionReason}
		}
		event := approvalConsoleRow(t, db, action, payout.String(), after, 0)
		_, err := decideAsRuntime(t, db, PayoutDecisionRequest{WithdrawalID: payout, Approve: approve,
			Reason: approvalDecisionReason, Operator: "operator:console", ConsoleAuditEventID: event})
		requireApprovalRefusal(t, err, PayoutApprovalWhileRecover)
	}
	if got := heldPayoutState(t, db, payout); !strings.HasPrefix(got, "needs_approval/-/-/false/false ") {
		t.Fatalf("a refused decision left the payout %s", got)
	}
}

// The mode and the limits change together, once per console decision, with the person; nothing malformed is kept.
func TestTheApprovalSettingsChangeOncePerConsoleDecision(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	request := PayoutApprovalSettingsRequest{
		Mode: "manual", Destination24hUSD: "2500", InstallHourUSD: "7500.5", InstallDayUSD: "20000",
		InstallHourPayouts: 30, InstallDayPayouts: 250, NewDestinations24hUSD: "1500.25", KnownAfterDays: 5,
		Reason: "a new treasury policy", Operator: "operator:console",
	}
	recorded := func(r PayoutApprovalSettingsRequest) map[string]any {
		return map[string]any{
			"mode": r.Mode, "destination_24h_usd": r.Destination24hUSD, "install_hour_usd": r.InstallHourUSD,
			"install_day_usd": r.InstallDayUSD, "install_hour_payouts": r.InstallHourPayouts,
			"install_day_payouts": r.InstallDayPayouts, "new_destinations_24h_usd": r.NewDestinations24hUSD,
			"known_after_days": r.KnownAfterDays, "reason": r.Reason,
		}
	}
	set := func(r PayoutApprovalSettingsRequest) error {
		var err error
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			_, err = SetPayoutApprovalSettings(context.Background(), runtime, r)
		})
		return err
	}
	for name, change := range map[string]func(*PayoutApprovalSettingsRequest){
		"an unknown mode":       func(r *PayoutApprovalSettingsRequest) { r.Mode = "sometimes" },
		"a zero limit":          func(r *PayoutApprovalSettingsRequest) { r.InstallDayUSD = "0" },
		"a tenth of a cent":     func(r *PayoutApprovalSettingsRequest) { r.InstallHourUSD = "1.001" },
		"no count":              func(r *PayoutApprovalSettingsRequest) { r.InstallHourPayouts = 0 },
		"no reason":             func(r *PayoutApprovalSettingsRequest) { r.Reason = " " },
		"not a USD amount":      func(r *PayoutApprovalSettingsRequest) { r.Destination24hUSD = "lots" },
		"a ceiling of 10^15":    func(r *PayoutApprovalSettingsRequest) { r.InstallDayUSD = "1000000000000000" },
		"a negative limit":      func(r *PayoutApprovalSettingsRequest) { r.Destination24hUSD = "-1" },
		"a day count too big":   func(r *PayoutApprovalSettingsRequest) { r.InstallDayPayouts = 2_000_000_000 },
		"no new-address budget": func(r *PayoutApprovalSettingsRequest) { r.NewDestinations24hUSD = "0" },
		"no days to be known":   func(r *PayoutApprovalSettingsRequest) { r.KnownAfterDays = 0 },
		"a year and a day":      func(r *PayoutApprovalSettingsRequest) { r.KnownAfterDays = 366 },
	} {
		bad := request
		change(&bad)
		bad.ConsoleAuditEventID = approvalConsoleRow(t, db, payoutApprovalConsoleAction, "install", recorded(bad), 0)
		if err := set(bad); !errors.Is(err, ErrInvalidPayoutApproval) {
			t.Fatalf("%s: %v, want refused", name, err)
		}
	}
	other := request
	other.Mode = "off"
	request.ConsoleAuditEventID = approvalConsoleRow(t, db, payoutApprovalConsoleAction, "install", recorded(other), 0)
	if err := set(request); !errors.Is(err, ErrInvalidPayoutApproval) || !strings.Contains(err.Error(), "another decision") {
		t.Fatalf("a console row with another mode: %v", err)
	}

	request.ConsoleAuditEventID = approvalConsoleRow(t, db, payoutApprovalConsoleAction, "install", recorded(request), 0)
	if err := set(request); err != nil {
		t.Fatal(err)
	}
	saved, err := ReadPayoutApprovalSettings(context.Background(), db)
	if err != nil || saved.Mode != "manual" || saved.Destination24hUSD.String() != "2500" ||
		saved.InstallHourUSD.String() != "7500.5" || saved.InstallDayUSD.String() != "20000" ||
		saved.InstallHourPayouts != 30 || saved.InstallDayPayouts != 250 ||
		saved.NewDestinations24hUSD.String() != "1500.25" || saved.KnownAfterDays != 5 ||
		saved.ChangedBy == nil || *saved.ChangedBy != "owner@example.test" || saved.ChangedAt == nil {
		t.Fatalf("the saved settings: %+v, %v", saved, err)
	}
	var audits string
	if err := db.Raw(`SELECT string_agg(actor_id || ' ' || (before_state ->> 'mode') || '>' || (after_state ->> 'mode'), ',')
	                    FROM audit_events WHERE action = 'payout_approval.configured'`).Scan(&audits).Error; err != nil ||
		audits != "owner@example.test off>manual" {
		t.Fatalf("the settings' audit rows: %q %v", audits, err)
	}
	if err := set(request); !errors.Is(err, ErrInvalidPayoutApproval) || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("one console decision set twice: %v", err)
	}
}

// The runtime's password alone cannot turn the approval off or raise a limit: the runtime changes the settings only to
// what a person's console decision of the last few minutes records, newer than their last change, naming that person.
func TestTheRuntimeChangesTheApprovalOnlyAsAPersonDecided(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	decided := func(mode string, age time.Duration) {
		approvalConsoleRow(t, db, payoutApprovalConsoleAction, "install", map[string]any{
			"mode": mode, "destination_24h_usd": "5000", "install_hour_usd": "10000.00", "install_day_usd": "25000",
			"install_hour_payouts": 60, "install_day_payouts": 500, "new_destinations_24h_usd": "1000",
			"known_after_days": 3, "reason": "a new treasury policy",
		}, age)
	}
	// A change dated long ago: the database dates it itself, or a later replay would find it newer.
	set := func(mode, by string) (err error) {
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Exec(`UPDATE payout_approval_settings SET mode = ?, changed_by = ?, changed_at = '2001-01-01Z'`,
				mode, by).Error
		})
		return err
	}
	const refusal = "the payout approval changes only as a person's console decision of the last few minutes records it"
	testutil.RequireRefusal(t, set("manual", "owner@example.test"), "42501", refusal, "a change no person decided")
	decided("auto", 0)
	testutil.RequireRefusal(t, set("manual", "owner@example.test"), "42501", refusal, "a change to another mode")
	decided("manual", 10*time.Minute)
	testutil.RequireRefusal(t, set("manual", "owner@example.test"), "42501", refusal, "a decision of 10 minutes ago")
	decided("manual", 0)
	testutil.RequireRefusal(t, set("manual", "someone@example.test"), "42501", refusal, "a change naming another")
	// Each value as the decision recorded it: a limit raised past it is no decision of the person's.
	for _, raised := range []string{
		"destination_24h_usd = 5001", "install_hour_usd = 10001", "install_day_usd = 25001",
		"install_hour_payouts = 61", "install_day_payouts = 501", "new_destinations_24h_usd = 1001", "known_after_days = 4",
	} {
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			testutil.RequireRefusal(t, runtime.Exec(`
				UPDATE payout_approval_settings SET mode = 'manual', changed_by = 'owner@example.test', `+raised).Error,
				"42501", refusal, "a change of "+raised)
		})
	}
	if err := set("manual", "owner@example.test"); err != nil {
		t.Fatalf("the change the console recorded: %v", err)
	}
	testutil.RequireRefusal(t, set("auto", "owner@example.test"), "42501", refusal, "an older decision replayed")
	var recent bool
	if err := db.Raw(`SELECT changed_at > clock_timestamp() - interval '1 minute' FROM payout_approval_settings`).
		Scan(&recent).Error; err != nil || !recent {
		t.Fatalf("the change kept the time its writer gave (%v)", err)
	}
}
