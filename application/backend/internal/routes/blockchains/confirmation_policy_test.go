package blockchains

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func seedPolicyNetwork(t *testing.T, db *gorm.DB, namespace, reference, network string, count int64) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'C')`,
		coinID, "coin-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Chain', 'C', ?, true)`, chainID, "chain-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'policy door test', 'C', ?)`, blockchainID, chainID, network)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: namespace, Reference: reference,
		NativeDecimals: 8, RequiredConfirmations: count,
		ProvisioningReason: "policy door test", VerificationSource: "test",
	}}, "policy-door-test"); err != nil {
		t.Fatalf("provision %s:%s: %v", namespace, reference, err)
	}
	return blockchainID
}

// The Bitcoin runtime refuses to start on a count its reorg depth reaches, so the door refuses to set one.
func TestTheDoorKeepsABitcoinCountAboveTheReorgDepth(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	bitcoin := seedPolicyNetwork(t, db, "bip122", "00000008819873e925422c1f", string(models.BitcoinSignet), 6)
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
	set := func(network uuid.UUID, count int64) error {
		body := fmt.Sprintf(`{"required_confirmation_count":%d,"change_reason":"door test"}`, count)
		request := httptest.NewRequest(http.MethodPost,
			"/api/v1/networks/"+network.String()+"/confirmation-policy", bytes.NewReader([]byte(testutil.ConsoleBoundBody(t, db,
				"admin_console.confirmation_policy.configure", "blockchain", network.String(), body))))
		request.Header.Set("Content-Type", "application/json")
		request.SetPathValue("network_id", network.String())
		return handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(t, request, "console"))
	}
	head := func(network uuid.UUID) string {
		var value string
		if err := db.Raw(`SELECT head.policy_version || '/' || policy.required_confirmation_count
			  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
			 WHERE head.blockchain_id = ?`, network).Row().Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	refused := func(count int64, depth string) {
		t.Helper()
		before := head(bitcoin)
		err := set(bitcoin, count)
		var refusal *apperr.Error
		want := "must require more than BITCOIN_CANONICAL_MAX_REORG_DEPTH (" + depth + ") confirmations"
		if !errors.As(err, &refusal) || refusal.Kind != apperr.Invalid || !strings.Contains(refusal.Public, want) {
			t.Fatalf("count %d at depth %s = %v, want the refusal %q", count, depth, err, want)
		}
		if after := head(bitcoin); after != before {
			t.Fatalf("a refused count moved the policy from %s to %s", before, after)
		}
	}

	t.Setenv("BITCOIN_CANONICAL_MAX_REORG_DEPTH", "5")
	refused(1, "5")
	refused(5, "5")
	if err := set(bitcoin, 7); err != nil || head(bitcoin) != "2/7" {
		t.Fatalf("count 7 at depth 5 = %v, policy %s; want version 2 at 7", err, head(bitcoin))
	}
	t.Setenv("BITCOIN_CANONICAL_MAX_REORG_DEPTH", "7")
	refused(6, "7")
	if err := set(bitcoin, 8); err != nil || head(bitcoin) != "3/8" {
		t.Fatalf("count 8 at depth 7 = %v, policy %s; want version 3 at 8", err, head(bitcoin))
	}
	// Other families take reorg cases instead: the Bitcoin depth does not bind them.
	if err := set(tron, 1); err != nil || head(tron) != "2/1" {
		t.Fatalf("a Tron count of 1 = %v, policy %s; want version 2 at 1", err, head(tron))
	}
}

// Raised, the count reaches every transaction still confirming on that network and nothing else: a confirmed payment
// never goes back to pending. Lowered, it reaches none.
func TestARaisedCountReachesTheTransactionsStillConfirming(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	tron := seedPolicyNetwork(t, db, "tron", "0x2b6653dc", string(models.TronTestnetNile), 19)
	other := seedPolicyNetwork(t, db, "bip122", "00000008819873e925422c1f", string(models.BitcoinSignet), 19)
	for _, network := range []uuid.UUID{tron, other} {
		testutil.MustExec(t, db, `
			INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, inclusion_position, inclusion_block_hash,
				effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
				remaining_confirmation_count, progress_percent, required_position, confirmation_calculated_at,
				confirmed_at, reverted_at)
			SELECT gen_random_uuid(), head.blockchain_id, row.state, row.state, row.inclusion, 'block-' || row.inclusion,
			       head.policy_id, head.policy_version, 19, row.current, GREATEST(19 - row.current, 0),
			       LEAST(100, row.current * 100 / 19), row.inclusion + 18, now(),
			       CASE row.state WHEN 'confirmed' THEN now() END, CASE row.state WHEN 'reverted' THEN now() END
			  FROM confirmation_policy_heads AS head,
			       (VALUES ('detected', 100, 0), ('confirming', 90, 10), ('confirmed', 80, 20), ('reverted', NULL, 0))
			           AS row(state, inclusion, current)
			 WHERE head.blockchain_id = ?`, network)
	}
	rows := func(network uuid.UUID) string {
		t.Helper()
		var state string
		if err := db.Raw(`SELECT string_agg(state || ' ' || current_confirmation_count || '/' || required_confirmation_count ||
			' ' || remaining_confirmation_count || ' left ' || progress_percent || '% at ' || COALESCE(required_position::text, '-')
			|| ' v' || effective_policy_version, ', ' ORDER BY tx_hash) FROM chain_transactions WHERE blockchain_id = ?`,
			network).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
		return state
	}
	handler := NewHandler(repositories.NewRepositories(testutil.RuntimeRoleDB(t, db)), nil, 0, config.ModeMainnet)
	set := func(count int64) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+tron.String()+"/confirmation-policy",
			strings.NewReader(testutil.ConsoleBoundBody(t, db, "admin_console.confirmation_policy.configure", "blockchain",
				tron.String(), fmt.Sprintf(`{"required_confirmation_count":%d,"change_reason":"count test"}`, count))))
		request.Header.Set("Content-Type", "application/json")
		request.SetPathValue("network_id", tron.String())
		if err := handler.SetConfirmationPolicy(httptest.NewRecorder(), testutil.AsAPIKey(t, request, "console")); err != nil {
			t.Fatalf("set the count to %d: %v", count, err)
		}
	}
	const at19 = "confirmed 20/19 0 left 100% at 98 v1, confirming 10/19 9 left 52% at 108 v1, " +
		"detected 0/19 19 left 0% at 118 v1, reverted 0/19 19 left 0% at - v1"
	if got := rows(tron); got != at19 {
		t.Fatalf("premise: %s, want %s", got, at19)
	}
	set(30)
	const at30 = "confirmed 20/19 0 left 100% at 98 v1, confirming 10/30 20 left 33% at 119 v2, " +
		"detected 0/30 30 left 0% at 129 v2, reverted 0/19 19 left 0% at - v1"
	if got := rows(tron); got != at30 {
		t.Errorf("raised to 30: %s, want %s", got, at30)
	}
	set(25)
	if got := rows(tron); got != at30 {
		t.Errorf("lowered to 25: %s, want %s", got, at30)
	}
	if got := rows(other); got != at19 {
		t.Errorf("the other network's: %s, want %s", got, at19)
	}
}

// A CHECK holds activated_at at or after the server-defaulted created_at: a host behind the database is refused.
func TestTheDoorActivatesAPolicyOnTheDatabaseClock(t *testing.T) {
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
	outer := runtime.Begin()
	defer outer.Rollback()
	var started time.Time
	if err := outer.Raw("SELECT CURRENT_TIMESTAMP").Scan(&started).Error; err != nil {
		t.Fatal(err)
	}
	// The process clock moves on; the transaction's database time does not.
	testutil.MustExec(t, outer, "SELECT pg_sleep(0.05)")

	handler := NewHandler(repositories.NewRepositories(outer), nil, 0, config.ModeMainnet)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+tron.String()+"/confirmation-policy",
		strings.NewReader(testutil.ConsoleBoundBody(t, db, "admin_console.confirmation_policy.configure", "blockchain",
			tron.String(), `{"required_confirmation_count":20,"change_reason":"clock test"}`)))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("network_id", tron.String())
	recorder := httptest.NewRecorder()
	if err := handler.SetConfirmationPolicy(recorder, testutil.AsAPIKey(t, request, "console")); err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if err := outer.Commit().Error; err != nil {
		t.Fatalf("commit: %v", err)
	}

	var stamps struct {
		PolicyActivatedAt time.Time `gorm:"column:policy_activated_at"`
		PolicyCreatedAt   time.Time `gorm:"column:policy_created_at"`
	}
	if err := db.Raw(`
		SELECT policy.activated_at AS policy_activated_at, policy.created_at AS policy_created_at
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ? AND policy.version = 2`, tron).Scan(&stamps).Error; err != nil {
		t.Fatal(err)
	}
	var response struct {
		ActivatedAt time.Time `json:"at"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode the response: %v", err)
	}
	for name, at := range map[string]time.Time{
		"policy activated_at": stamps.PolicyActivatedAt, "policy created_at": stamps.PolicyCreatedAt,
		"response at": response.ActivatedAt,
	} {
		if !at.Equal(started) {
			t.Errorf("%s = %s, want the database time %s", name, at.UTC(), started.UTC())
		}
	}
}
