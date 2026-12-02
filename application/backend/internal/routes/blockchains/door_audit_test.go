package blockchains

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatless/internal/apperr"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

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
		request := httptest.NewRequest(http.MethodPost, "/api/v1/blockchains/"+tron.String()+"/confirmation-policy",
			strings.NewReader(body))
		request.SetPathValue("id", tron.String())
		return handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(t, request, "policy-key"))
	}
	head := func() string {
		var value string
		if err := db.Raw(`SELECT head.policy_version || '/' || policy.required_confirmation_count || '/' ||
			       policy.created_by || '/' || head.activated_by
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
	if rows := doorAuditRows(t, db, "confirmation_policy.configure", tron.String()); len(rows) != 0 || head() != seeded {
		t.Fatalf("refused bodies left audit rows %+v and the policy at %s", rows, head())
	}

	if err := set(`{"required_confirmation_count": 30, "change_reason": "raise Nile to 30"}`); err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if got := head(); got != "2/30/operator:policy-key/operator:policy-key" {
		t.Fatalf("the policy reads %s, want version 2 at 30 created and activated by operator:policy-key", got)
	}
	rows := doorAuditRows(t, db, "confirmation_policy.configure", tron.String())
	if len(rows) != 1 || rows[0].ActorID != "operator:policy-key" ||
		rows[0].Before != `{"version": 1, "required_confirmation_count": 19}` ||
		rows[0].After != `{"version": 2, "change_reason": "raise Nile to 30", "required_confirmation_count": 30}` {
		t.Fatalf("audit rows %+v, want one naming operator:policy-key from 19 to 30", rows)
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
	id := constants.DeriveBlockchainID("evm-137")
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
	if rows := doorAuditRows(t, db, "blockchain.stage", constants.DeriveBlockchainID("evm-138").String()); len(rows) != 0 {
		t.Fatalf("a refused staging left audit rows %+v", rows)
	}
}
