package xrploutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every line read fails: the issuer's account_info is part of each read.
type issuerUnreadableNode struct{ *issuedNode }

func (n issuerUnreadableNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("read the XRPL issuer " + issuerAddress + ": actNotFound")
}

const unpayableReason = "the issuer account no longer exists"

// The row the console's door writes as fiatless_admin before it calls the backend.
func failPayoutConsoleRow(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	id := uuid.New()
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		mustExec(t, admin, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.withdrawals.fail', 'withdrawal', ?,
			        jsonb_build_object('reason', ?::text), clock_timestamp())`, id, withdrawalID.String(), unpayableReason)
	})
	return id.String()
}

// The console's call, through the route, as the role the API server runs as.
func failPayoutRoute(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, body map[string]any) (int, map[string]any) {
	t.Helper()
	digest := sha256.Sum256([]byte("console-service-key"))
	verifier, err := apiauth.NewVerifier(
		`[{"id":"console","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["admin:chains"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate("console-service-key")
	if !ok {
		t.Fatal("authenticate the console key")
	}
	var (
		status  int
		decoded map[string]any
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		router := routes.NewRouter(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(apiauth.WithPrincipal(r.Context(), principal)))
			})
		})
		publicapi.NewFailPayoutHandler(runtime).Register(router)
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
			"/api/v1/admin/payouts/"+withdrawalID.String()+"/fail", strings.NewReader(string(encoded)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("decode %d %s: %v", response.Code, response.Body.String(), err)
		}
		status = response.Code
	})
	return status, decoded
}

func refusalCode(body map[string]any) any {
	envelope, _ := body["error"].(map[string]any)
	return envelope["code"]
}

// Before, a payout whose issuer cannot be read waited for good: never claimed or set aside, and no door failed it.
// Once it has waited past the bound, the console's door fails it.
func TestAnXRPLPayoutWhoseIssuerCannotBeReadIsFailedFromTheConsoleOnceOverdue(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`,
		f.fixture.withdrawalID)
	// Requested just now: the fixture backdates it an hour.
	requestedAt := func(at string) {
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET created_at = `+at+`, updated_at = GREATEST(updated_at, `+at+`)
				WHERE id = ?`, f.withdrawalID)
		})
	}
	requestedAt("now()")
	node := issuerUnreadableNode{&issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
	}}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: "xrpl-issuer", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: LeaseDuration, LedgerWindow: 20, FeeDrops: testFeeDrops,
		})
		if err != nil {
			t.Fatal(err)
		}
		for cycle := 0; cycle < 3*quarantine.Threshold; cycle++ {
			if err := worker.ProcessNext(context.Background()); err == nil ||
				!strings.Contains(err.Error(), "actNotFound") {
				t.Fatalf("cycle %d = %v, want the issuer unreadable", cycle, err)
			}
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/0" || testutil.SetAsideState(t, f.db, quarantine.Payout, f.withdrawalID) != "none" {
		t.Fatalf("the payout is %s, want waiting in the queue, never set aside", got)
	}

	decision := func(id uuid.UUID) map[string]any {
		return map[string]any{"reason": unpayableReason, "console_audit_event_id": failPayoutConsoleRow(t, f.db, id)}
	}
	if status, body := failPayoutRoute(t, f.db, f.withdrawalID, decision(f.withdrawalID)); status != http.StatusConflict ||
		refusalCode(body) != ops.FailPayoutInItsLane {
		t.Fatalf("inside the bound: %d %v, want 409 %s", status, body, ops.FailPayoutInItsLane)
	}
	requestedAt("created_at - interval '2 hours'")
	if status, _ := failPayoutRoute(t, f.db, f.withdrawalID, map[string]any{"reason": unpayableReason}); status !=
		http.StatusBadRequest {
		t.Fatalf("without the console's audit row: %d, want 400", status)
	}
	status, body := failPayoutRoute(t, f.db, f.withdrawalID, decision(f.withdrawalID))
	_, constant := body["failure_code"]
	if status != http.StatusOK || body["payout_id"] != f.withdrawalID.String() || constant ||
		body["set_aside"] != false || body["released_holds"] != float64(0) || body["by"] != "owner@example.test" ||
		body["at"] == nil {
		t.Fatalf("past the bound: %d %v, want 200 and the failure, without its constants", status, body)
	}
	if got := f.scalar(t, `
		SELECT w.status || '/' || w.failure_code || ' events=' ||
		       (SELECT count(*) FROM outbox_events WHERE aggregate_id = w.id::text AND event_type = 'payout.failed')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != "failed/failed_by_operator events=1" {
		t.Fatalf("the payout is %s", got)
	}
	if status, body := failPayoutRoute(t, f.db, f.withdrawalID, decision(f.withdrawalID)); status !=
		http.StatusConflict || refusalCode(body) != ops.FailPayoutNotQueued {
		t.Fatalf("a second call: %d %v, want 409 %s", status, body, ops.FailPayoutNotQueued)
	}
	ghost := uuid.New()
	if status, _ := failPayoutRoute(t, f.db, ghost, decision(ghost)); status != http.StatusNotFound {
		t.Fatalf("no such payout: %d, want 404", status)
	}
}

// A rejected XRPL send requeues with its holds, and its bytes may land until the ledger window closes.
func TestThePayoutDoorWaitsUntilARejectedXRPLSendIsProvenAbsent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("telINSUF_FEE_P")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range quarantine.Threshold {
			if err := quarantine.Fail(runtime, quarantine.Item{
				Lane: quarantine.Payout, ID: f.withdrawalID, BlockchainID: f.blockchainID,
			}, "payout_claim_refused"); err != nil {
				t.Fatal(err)
			}
		}
	})
	door := func() (ops.FailedPayout, error) {
		var (
			failed ops.FailedPayout
			err    error
		)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			failed, err = ops.FailPayout(context.Background(), runtime, ops.FailPayoutRequest{
				WithdrawalID: f.withdrawalID, Operator: "operator@example.test", Reason: unpayableReason,
			})
		})
		return failed, err
	}
	holds := func() string {
		return f.scalar(t, `SELECT string_agg(status || ':' || COALESCE(release_reason_code, '-'), ',' ORDER BY purpose)
			FROM withdrawal_reservations WHERE withdrawal_id = ?`, f.withdrawalID)
	}
	var refusal *ops.FailPayoutRefusal
	if _, err := door(); !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutSendMayLand {
		t.Fatalf("inside the ledger window: %v, want %s", err, ops.FailPayoutSendMayLand)
	}
	if got := holds(); got != "active:-,active:-" {
		t.Fatalf("holds after the refused door = %s, want both active", got)
	}

	// The scanner reads past the last ledger the bytes named, one more for the rewind.
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, prepared.LastLedgerSequence+1, strings.Repeat("2", 64), strings.Repeat("3", 64))
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_id = ?, last_block_hash = ?,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND stream = 'live:xrpl:canonical:v1'`,
		prepared.LastLedgerSequence+2, blockID, strings.Repeat("2", 64), f.blockchainID)
	failed, err := door()
	if err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("once the send is proven absent: %+v, %v; want failed with both holds released", failed, err)
	}
	if got := holds(); got != "released:failed_by_operator,released:failed_by_operator" {
		t.Fatalf("holds = %s, want both released by the door", got)
	}
}
