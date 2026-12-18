package blockchains

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type doorAuditRow struct {
	ActorID string `gorm:"column:actor_id"`
	Before  string `gorm:"column:before_state"`
	After   string `gorm:"column:after_state"`
}

func doorAuditRows(t *testing.T, db *gorm.DB, action, targetID string) []doorAuditRow {
	t.Helper()
	var rows []doorAuditRow
	if err := db.Raw(`SELECT actor_id, COALESCE(before_state::text, '') AS before_state, after_state::text AS after_state
		FROM audit_events WHERE action = ? AND target_id = ? ORDER BY occurred_at`, action, targetID).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// The console's own row names the person; the backend's names the key that changed the policy, in the same transaction.
func TestTheConfirmationPolicyDoorRecordsTheKeyAndRefusesAnAmbiguousBody(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	tron := seedPolicyNetwork(t, db, "tron", "0x2b6653dc", string(models.TronTestnetNile), 19)
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	handler := NewHandler(repositories.NewRepositories(runtime), nil, 0, config.ModeMainnet)
	set := func(body string) error {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+tron.String()+"/confirmation-policy",
			strings.NewReader(testutil.ConsoleBoundBody(t, db, "admin_console.confirmation_policy.configure",
				"blockchain", tron.String(), body)))
		request.Header.Set("Content-Type", "application/json")
		request.SetPathValue("network_id", tron.String())
		return handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(t, request, "policy-key"))
	}
	head := func() string {
		var value string
		if err := db.Raw(`SELECT head.policy_version || '/' || policy.required_confirmation_count || '/' ||
			       policy.created_by
			  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
			 WHERE head.blockchain_id = ?`, tron).Row().Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}

	seeded := head()
	// The console audits the lower-case member; Go would have applied the upper-case one.
	for _, body := range []string{
		`{"required_confirmation_count": 30, "change_reason": "raise Nile to 30", "REQUIRED_CONFIRMATION_COUNT": 1}`,
		`{"required_confirmation_count": 30, "change_reason": "raise Nile to 30", "required_confirmation_count": 1}`,
		`{"required_confirmation_count": 30, "change_reason": "raise Nile to 30", "submitted_by": "x"}`,
	} {
		var refusal *apperr.Error
		if err := set(body); !errors.As(err, &refusal) || refusal.Kind != apperr.Invalid ||
			refusal.Public != "invalid request body" {
			t.Fatalf("%s = %v, want the body refused", body, err)
		}
	}
	// The database refused a NUL with a 500; the rest reached the policy and the console as sent.
	for _, reason := range []string{" ", `a\u0000b`, `\u001b[31mred`, `\u202eevil`, strings.Repeat("r", 201)} {
		var refusal *apperr.Error
		if err := set(`{"required_confirmation_count": 30, "change_reason": "` + reason + `"}`); !errors.As(err,
			&refusal) || refusal.Kind != apperr.Invalid || refusal.Public != "change_reason must be 1 to 200 printable characters" {
			t.Fatalf("the reason %q = %v, want it refused", reason, err)
		}
	}
	if rows := doorAuditRows(t, db, "confirmation_policy.configure", tron.String()); len(rows) != 0 || head() != seeded {
		t.Fatalf("refused bodies left audit rows %+v and the policy at %s", rows, head())
	}

	if err := set(`{"required_confirmation_count": 30, "change_reason": "raise Nile to 30"}`); err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if got := head(); got != "2/30/operator:policy-key" {
		t.Fatalf("the policy reads %s, want version 2 at 30 created by operator:policy-key", got)
	}
	rows := doorAuditRows(t, db, "confirmation_policy.configure", tron.String())
	if len(rows) != 1 || rows[0].ActorID != "owner@example.test" ||
		rows[0].Before != `{"version": 1, "required_confirmation_count": 19}` ||
		rows[0].After != `{"version": 2, "change_reason": "raise Nile to 30", "required_confirmation_count": 30}` {
		t.Fatalf("audit rows %+v, want one naming the console row's person from 19 to 30", rows)
	}
	// A refused change rolls back with its row.
	if err := set(`{"required_confirmation_count": 30, "change_reason": "again"}`); err == nil ||
		!strings.Contains(err.Error(), "already requires 30 confirmations") {
		t.Fatalf("setting the count it already has = %v, want the conflict", err)
	}
	if rows := doorAuditRows(t, db, "confirmation_policy.configure", tron.String()); len(rows) != 1 {
		t.Fatalf("a refused change left %d audit rows, want the one", len(rows))
	}
}

func TestTheStagingDoorRecordsTheKeyThatStagedTheNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	status, body := postBlockchain(t, runtimeStagingHandler(t, db, 137, "0x89"), validDynamicEVMRequest(137))
	if status != http.StatusAccepted {
		t.Fatalf("stage = %d %v", status, body)
	}
	id := chainids.DeriveBlockchainID("evm-137")
	rows := doorAuditRows(t, db, "blockchain.stage", id.String())
	if len(rows) != 1 || rows[0].ActorID != "operator:console" || rows[0].Before != "" ||
		!strings.Contains(rows[0].After, `"code": "evm-137"`) || !strings.Contains(rows[0].After, body["config_digest"].(string)) {
		t.Fatalf("audit rows %+v, want one naming operator:console with the staged digest", rows)
	}
	// The same network with a member in another case is refused before anything is staged.
	if status, _ := postBlockchain(t, runtimeStagingHandler(t, db, 138, "0x8a"),
		`{"name":"Other","symbol":"O","chain_id":138,"CHAIN_ID":137}`); status != http.StatusBadRequest {
		t.Fatalf("an ambiguous staging body = %d, want 400", status)
	}
	if rows := doorAuditRows(t, db, "blockchain.stage", chainids.DeriveBlockchainID("evm-138").String()); len(rows) != 0 {
		t.Fatalf("a refused staging left audit rows %+v", rows)
	}
}

// An API door's row names the request that made the change (the request middleware puts its id, the peer
// and the user agent on the request's context); a console call's id is the console request's own.
func TestAnAPIDoorsAuditRowNamesTheRequestThatMadeTheChange(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	tron := seedPolicyNetwork(t, db, "tron", "0x2b6653dc", string(models.TronTestnetNile), 19)
	handler := NewHandler(repositories.NewRepositories(db), nil, 0, config.ModeMainnet)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+tron.String()+"/confirmation-policy",
		strings.NewReader(testutil.ConsoleBoundBody(t, db, "admin_console.confirmation_policy.configure", "blockchain",
			tron.String(), `{"required_confirmation_count": 25, "change_reason": "raise Nile to 25"}`)))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("network_id", tron.String())
	ctx := reqctx.WithClient(reqctx.WithRequestID(request.Context(), "console-request-1"), "203.0.113.5:41234", "fiatless-console/1.0")
	if err := handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(t, request.WithContext(ctx), "policy-key")); err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	var source struct{ RequestID, SourceIP, UserAgent string }
	if err := db.Raw(`SELECT request_id, host(source_ip) AS source_ip, user_agent FROM audit_events
		WHERE action = 'confirmation_policy.configure' AND target_id = ?`, tron.String()).Scan(&source).Error; err != nil {
		t.Fatal(err)
	}
	if source.RequestID != "console-request-1" || source.SourceIP != "203.0.113.5" || source.UserAgent != "fiatless-console/1.0" {
		t.Fatalf("the door's audit row names %+v, want the request, its peer and its user agent", source)
	}
}
