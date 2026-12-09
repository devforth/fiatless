package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

type attentionCaseFixture struct {
	CaseID       uuid.UUID
	BlockchainID uuid.UUID
	WithdrawalID uuid.UUID
	IntentID     uuid.UUID
}

func seedAttentionCase(t *testing.T, db *gorm.DB) attentionCaseFixture {
	t.Helper()
	fixture := seedPendingCase(t, db)

	escalate := db.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       attention_reason_code = 'broadcast_outcome_unknown',
		       attention_requested_at = clock_timestamp(),
		       last_safe_error_code = 'provider_timeout_outcome_unknown',
		       last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'pending'`, fixture.CaseID)
	if escalate.Error != nil || escalate.RowsAffected != 1 {
		t.Fatalf("escalate case to operator attention: rows=%d err=%v",
			escalate.RowsAffected, escalate.Error)
	}
	return fixture
}

func seedPendingCase(t *testing.T, db *gorm.DB) attentionCaseFixture {
	t.Helper()
	blockchainID, assetID := seedTronNetwork(t, db)
	suffix := blockchainID.String()[:8]

	owner := "outbound-worker-" + suffix
	withdrawalID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, requested_by, external_id
		) VALUES (?, ?, ?, 1.5, 'address',
		          'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio', 'normal', 'queued', ?, gen_random_uuid()::text)`,
		withdrawalID, blockchainID, assetID, owner)
	fence := claimForSigning(t, db, withdrawalID, owner)

	signedBytes := []byte{0x0a, 0x02, 0x4f, 0x21}
	digest := sha256.Sum256(append(signedBytes, withdrawalID[:]...))
	intentID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol, protocol_identity,
			tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at, tron_expiration
		) VALUES (?, ?, ?, ?, 1, ?, 'tron', '{"ref_block_bytes":"4f21"}'::jsonb,
		          ?, ?, ?, 'kms://test/treasury', ?, clock_timestamp(), clock_timestamp())`,
		intentID, withdrawalID, blockchainID, assetID, fence,
		strings.Repeat("ab", 32), signedBytes, digest[:], owner)

	caseID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO outbound_reconciliation_cases (
			id, blockchain_id, withdrawal_id,
			signed_transaction_intent_id, generation, reason_code, created_by
		) VALUES (?, ?, ?, ?, 1, 'ambiguous_broadcast', ?)`,
		caseID, blockchainID, withdrawalID, intentID, owner)

	return attentionCaseFixture{
		CaseID: caseID, BlockchainID: blockchainID,
		WithdrawalID: withdrawalID, IntentID: intentID,
	}
}

// A provisioned Tron network; returns it and its native asset.
func seedTronNetwork(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'reconciliation resolution test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	// A distinct CAIP-2 reference per fixture: chain_runtime_identities is unique, and one test seeds two networks.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x" + suffix,
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "reconciliation resolution test", VerificationSource: "test",
	}}, "resolve-case-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}

	var nativeAsset string
	if err := db.Raw(`
		SELECT id::text FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Scan(&nativeAsset).Error; err != nil {
		t.Fatalf("read provisioned native asset: %v", err)
	}
	assetID, err := uuid.Parse(nativeAsset)
	if err != nil {
		t.Fatalf("provisioning left no native asset: %q", nativeAsset)
	}
	return blockchainID, assetID
}

// As the lane claims: one fenced attempt.
func claimForSigning(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, owner string) int64 {
	t.Helper()
	claim := db.Exec(`
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL,
		       lease_owner = ?, lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + INTERVAL '10 minutes',
		       lease_fencing_token = lease_fencing_token + 1,
		       attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, owner, withdrawalID)
	if claim.Error != nil || claim.RowsAffected != 1 {
		t.Fatalf("claim withdrawal for signing: rows=%d err=%v", claim.RowsAffected, claim.Error)
	}
	var fence int64
	if err := db.Raw(`SELECT lease_fencing_token FROM withdrawals WHERE id = ?`,
		withdrawalID).Scan(&fence).Error; err != nil {
		t.Fatalf("read withdrawal fence: %v", err)
	}
	return fence
}

func caseStatus(t *testing.T, db *gorm.DB, caseID uuid.UUID) struct {
	Status       string     `gorm:"column:status"`
	Code         *string    `gorm:"column:resolution_code"`
	Actor        *string    `gorm:"column:resolution_actor_id"`
	AuditEventID *uuid.UUID `gorm:"column:resolution_audit_event_id"`
} {
	t.Helper()
	var row struct {
		Status       string     `gorm:"column:status"`
		Code         *string    `gorm:"column:resolution_code"`
		Actor        *string    `gorm:"column:resolution_actor_id"`
		AuditEventID *uuid.UUID `gorm:"column:resolution_audit_event_id"`
	}
	if err := db.Raw(`
		SELECT status, resolution_code, resolution_actor_id, resolution_audit_event_id
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, caseID).Scan(&row).Error; err != nil {
		t.Fatalf("reload case: %v", err)
	}
	return row
}

func TestResolveCaseClosesAnEscalatedCaseWithItsAuditEvent(t *testing.T) {
	db := testutilDB(t)
	fixture := seedAttentionCase(t, db)

	result, err := ResolveCase(context.Background(), db, ResolveCaseRequest{
		CaseID: fixture.CaseID, Outcome: CaseResolved, Code: "confirmed_on_chain",
		Operator: "alice@example.com",
		Reason:   "tx 0xab.. found in block 12345 with the expected amount and destination",
	})
	if err != nil {
		t.Fatalf("resolve reconciliation case: %v", err)
	}
	if result.AlreadyResolved {
		t.Fatal("a first resolution reported itself as a replay")
	}
	if result.Status != CaseResolved || result.ResolutionCode != "confirmed_on_chain" {
		t.Fatalf("result = %s/%s, want resolved/confirmed_on_chain", result.Status, result.ResolutionCode)
	}
	if result.AttentionReason != "broadcast_outcome_unknown" {
		t.Fatalf("attention reason = %q, want the escalation's own reason", result.AttentionReason)
	}
	if result.AuditEventID == uuid.Nil {
		t.Fatal("no audit event id was returned")
	}

	row := caseStatus(t, db, fixture.CaseID)
	if row.Status != "resolved" || derefString(row.Code) != "confirmed_on_chain" ||
		derefString(row.Actor) != "alice@example.com" {
		t.Fatalf("stored case = %s/%s/%s", row.Status, derefString(row.Code), derefString(row.Actor))
	}
	if row.AuditEventID == nil || *row.AuditEventID != result.AuditEventID {
		t.Fatalf("case audit link = %v, want %s", row.AuditEventID, result.AuditEventID)
	}

	var event struct {
		ActorType  string `gorm:"column:actor_type"`
		ActorID    string `gorm:"column:actor_id"`
		Action     string `gorm:"column:action"`
		TargetType string `gorm:"column:target_type"`
		TargetID   string `gorm:"column:target_id"`
		Before     string `gorm:"column:before_state"`
		After      string `gorm:"column:after_state"`
		Metadata   string `gorm:"column:metadata"`
	}
	if err := db.Raw(`
		SELECT actor_type, actor_id, action, target_type, target_id,
		       before_state::text AS before_state, after_state::text AS after_state,
		       metadata::text AS metadata
		  FROM audit_events WHERE id = ?
	`, result.AuditEventID).Scan(&event).Error; err != nil {
		t.Fatalf("read audit event: %v", err)
	}
	if event.ActorType != "admin_user" || event.ActorID != "alice@example.com" {
		t.Fatalf("audit actor = %s/%s", event.ActorType, event.ActorID)
	}
	if event.Action != "outbound_reconciliation_case.resolved" ||
		event.TargetType != "outbound_reconciliation_case" ||
		event.TargetID != fixture.CaseID.String() {
		t.Fatalf("audit action/target = %s %s/%s", event.Action, event.TargetType, event.TargetID)
	}
	if !strings.Contains(event.Before, "operator_attention") ||
		!strings.Contains(event.Before, "broadcast_outcome_unknown") {
		t.Fatalf("audit before_state does not describe the state replaced: %s", event.Before)
	}
	if !strings.Contains(event.After, "confirmed_on_chain") {
		t.Fatalf("audit after_state = %s", event.After)
	}
	for _, want := range []string{
		fixture.WithdrawalID.String(), fixture.IntentID.String(),
		"tx 0xab.. found in block 12345",
	} {
		if !strings.Contains(event.Metadata, want) {
			t.Fatalf("audit metadata is missing %q: %s", want, event.Metadata)
		}
	}

	err = db.Exec(`UPDATE audit_events SET actor_id = 'somebody-else' WHERE id = ?`,
		result.AuditEventID).Error
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("audit mutation error = %v, want the append-only refusal", err)
	}

	var withdrawalStatus string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, fixture.WithdrawalID).
		Scan(&withdrawalStatus).Error; err != nil {
		t.Fatalf("reload withdrawal: %v", err)
	}
	if withdrawalStatus != "signing" {
		t.Fatalf("withdrawal status = %q, want it left to the outbound lane", withdrawalStatus)
	}
}

func TestResolveCaseIsIdempotentAndRefusesADifferentVerdict(t *testing.T) {
	db := testutilDB(t)
	fixture := seedAttentionCase(t, db)

	request := ResolveCaseRequest{
		CaseID: fixture.CaseID, Outcome: CaseCancelled, Code: "never_broadcast",
		Operator: "alice@example.com", Reason: "no transaction with this hash exists on chain",
	}
	first, err := ResolveCase(context.Background(), db, request)
	if err != nil {
		t.Fatalf("first resolution: %v", err)
	}

	replay, err := ResolveCase(context.Background(), db, request)
	if err != nil {
		t.Fatalf("replayed resolution: %v", err)
	}
	if !replay.AlreadyResolved || replay.AuditEventID != first.AuditEventID {
		t.Fatalf("replay = already:%v audit:%s, want already:true audit:%s",
			replay.AlreadyResolved, replay.AuditEventID, first.AuditEventID)
	}
	var auditRows int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE target_id = ? AND action LIKE 'outbound_reconciliation_case.%'
	`, fixture.CaseID.String()).Scan(&auditRows).Error; err != nil {
		t.Fatal(err)
	}
	if auditRows != 1 {
		t.Fatalf("audit rows for the case = %d, want exactly 1", auditRows)
	}

	different := request
	different.Outcome = CaseResolved
	different.Code = "confirmed_on_chain"
	different.Operator = "bob@example.com"
	if _, err := ResolveCase(context.Background(), db, different); !errors.Is(err, ErrCaseResolvedDifferently) {
		t.Fatalf("conflicting resolution error = %v, want ErrCaseResolvedDifferently", err)
	}
	row := caseStatus(t, db, fixture.CaseID)
	if row.Status != "cancelled" || derefString(row.Actor) != "alice@example.com" {
		t.Fatalf("the first resolution did not stand: %s by %s", row.Status, derefString(row.Actor))
	}
}

func TestResolveCaseRefusesWhatIsNotAwaitingAnOperator(t *testing.T) {
	db := testutilDB(t)

	pending := seedPendingCase(t, db)
	_, err := ResolveCase(context.Background(), db, ResolveCaseRequest{
		CaseID: pending.CaseID, Outcome: CaseResolved, Code: "confirmed_on_chain",
		Operator: "alice@example.com", Reason: "impatient",
	})
	if !errors.Is(err, ErrCaseNotAwaitingOperator) {
		t.Fatalf("pending case error = %v, want ErrCaseNotAwaitingOperator", err)
	}
	if got := caseStatus(t, db, pending.CaseID); got.Status != "pending" ||
		got.Code != nil || got.AuditEventID != nil {
		t.Fatalf("a refused resolution still changed the row: %+v", got)
	}

	running := seedPendingCase(t, db)
	claim := db.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'running', next_attempt_at = NULL,
		       lease_owner = 'outbound-worker', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
		       lease_fencing_token = lease_fencing_token + 1,
		       attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'pending'`, running.CaseID)
	if claim.Error != nil || claim.RowsAffected != 1 {
		t.Fatalf("claim case for a worker: rows=%d err=%v", claim.RowsAffected, claim.Error)
	}
	_, err = ResolveCase(context.Background(), db, ResolveCaseRequest{
		CaseID: running.CaseID, Outcome: CaseCancelled, Code: "never_broadcast",
		Operator: "alice@example.com", Reason: "impatient",
	})
	if !errors.Is(err, ErrCaseNotAwaitingOperator) {
		t.Fatalf("running case error = %v, want ErrCaseNotAwaitingOperator", err)
	}
	if got := caseStatus(t, db, running.CaseID); got.Status != "running" {
		t.Fatalf("a leased case was changed under its worker: %+v", got)
	}

	var auditRows int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events WHERE action LIKE 'outbound_reconciliation_case.%'
	`).Scan(&auditRows).Error; err != nil {
		t.Fatal(err)
	}
	if auditRows != 0 {
		t.Fatalf("refused resolutions wrote %d audit rows, want 0", auditRows)
	}
}

func TestResolveCaseValidatesItsRequest(t *testing.T) {
	db := testutilDB(t)
	fixture := seedAttentionCase(t, db)

	base := ResolveCaseRequest{
		CaseID: fixture.CaseID, Outcome: CaseResolved, Code: "confirmed_on_chain",
		Operator: "alice@example.com", Reason: "checked the chain",
	}
	for name, mutate := range map[string]func(*ResolveCaseRequest){
		"no case":      func(r *ResolveCaseRequest) { r.CaseID = uuid.Nil },
		"no outcome":   func(r *ResolveCaseRequest) { r.Outcome = "" },
		"bad outcome":  func(r *ResolveCaseRequest) { r.Outcome = "running" },
		"no code":      func(r *ResolveCaseRequest) { r.Code = "  " },
		"no operator":  func(r *ResolveCaseRequest) { r.Operator = " " },
		"no reason":    func(r *ResolveCaseRequest) { r.Reason = "" },
		"unknown case": func(r *ResolveCaseRequest) { r.CaseID = uuid.New() },
	} {
		request := base
		mutate(&request)
		if _, err := ResolveCase(context.Background(), db, request); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if got := caseStatus(t, db, fixture.CaseID).Status; got != "operator_attention" {
		t.Fatalf("case status after refusals = %q", got)
	}
}

// A set-aside case resolved by hand has nothing left to retry, so its mark goes with the resolution.
func TestResolveCaseEndsTheCasesSetAsideMark(t *testing.T) {
	db := testutilDB(t)
	fixture := seedAttentionCase(t, db)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range quarantine.Threshold {
			for _, item := range []quarantine.Item{
				{Lane: quarantine.Reconciliation, ID: fixture.CaseID, BlockchainID: fixture.BlockchainID},
				{Lane: quarantine.Payout, ID: fixture.WithdrawalID, BlockchainID: fixture.BlockchainID},
			} {
				if err := quarantine.Fail(runtime, item, "landed_adoption_refused"); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := ResolveCase(context.Background(), runtime, ResolveCaseRequest{
			CaseID: fixture.CaseID, Outcome: CaseCancelled, Code: "never_broadcast",
			Operator: "alice@example.com", Reason: "no transaction with this hash exists on chain",
		}); err != nil {
			t.Fatalf("resolve the set-aside case: %v", err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, fixture.CaseID); got != "none" {
		t.Fatalf("the resolved case is still set aside: %s", got)
	}
	// The payout is its lane's, not this door's.
	if got := testutil.SetAsideState(t, db, quarantine.Payout, fixture.WithdrawalID); got !=
		fmt.Sprintf("operator_attention/%d/landed_adoption_refused", quarantine.Threshold) {
		t.Fatalf("the payout's own case is %s, want it untouched", got)
	}
}

// The console's Resolve: the person its row names closes the case, on one audit row that names the key and the row;
// a row that records another decision closes nothing, and one row closes one case.
func TestTheConsoleResolvesACaseAsThePersonItsRowNames(t *testing.T) {
	db := testutilDB(t)
	fixture := seedAttentionCase(t, db)
	const reason = "the explorer shows it mined"
	decision := map[string]any{"outcome": CaseResolved, "code": "confirmed_on_chain", "reason": reason}
	request := func(after map[string]any) ResolveCaseRequest {
		return ResolveCaseRequest{CaseID: fixture.CaseID, Outcome: CaseResolved, Code: "confirmed_on_chain",
			Operator: "operator:console", Reason: reason, ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db,
				resolveCaseConsoleAction, "outbound_reconciliation_case", fixture.CaseID.String(), after)}
	}
	other := map[string]any{"outcome": CaseCancelled, "code": "confirmed_on_chain", "reason": reason}
	if _, err := ResolveCase(context.Background(), db, request(other)); !errors.Is(err, ErrInvalidConsoleDoor) {
		t.Fatalf("a row recording another outcome = %v, want it refused", err)
	}
	first := request(decision)
	resolved, err := ResolveCase(context.Background(), db, first)
	if err != nil || resolved.By != "owner@example.test" || resolved.Status != CaseResolved ||
		resolved.ConsoleAuditEventID != first.ConsoleAuditEventID {
		t.Fatalf("resolve = %+v, %v", resolved, err)
	}
	var audit string
	if err := db.Raw(`SELECT actor_id || ' ' || action || ' ' || (metadata ->> 'api_key') || ' ' ||
		(metadata ->> 'console_audit_event_id') FROM audit_events WHERE id = ?`, resolved.AuditEventID).
		Row().Scan(&audit); err != nil || audit != "owner@example.test outbound_reconciliation_case.resolved "+
		"operator:console "+first.ConsoleAuditEventID.String() {
		t.Fatalf("the door's audit row reads %q (%v)", audit, err)
	}
	if got := caseStatus(t, db, fixture.CaseID); got.Status != CaseResolved {
		t.Fatalf("case status = %q", got.Status)
	}
	if _, err := ResolveCase(context.Background(), db, first); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("the same row a second time = %v, want it refused", err)
	}
}
