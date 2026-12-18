package blockchains

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func runtimeDB(t *testing.T, owner *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return runtime
}

// As the console sends it: its row of the body written with owner first, the call made on db.
func setFeePolicy(t *testing.T, owner, db *gorm.DB, networkID, body string) (FeePolicyChange, error) {
	t.Helper()
	body = testutil.ConsoleBoundBody(t, owner, "admin_console.fee_policy.configure", "blockchain", networkID, body)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+networkID+"/fee-policy", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("network_id", networkID)
	response := httptest.NewRecorder()
	err := NewFeePolicyHandler(db).SetFeePolicy(response, testutil.AsAPIKey(t, request, "fee-key"))
	var change FeePolicyChange
	// A refusal writes no body; a change decodes whole.
	if decodeErr := json.Unmarshal(response.Body.Bytes(), &change); err != nil || decodeErr != nil {
		return FeePolicyChange{}, errors.Join(err, decodeErr)
	}
	return change, nil
}

func requireRefusal(t *testing.T, err error, kind apperr.Kind, fragment string) {
	t.Helper()
	var refusal *apperr.Error
	if !errors.As(err, &refusal) || refusal.Kind != kind || !strings.Contains(refusal.Public, fragment) {
		t.Fatalf("got %v, want a %v refusal saying %q", err, kind, fragment)
	}
}

// The confirmation count and the fee limits decide when money counts and what it may spend, so neither takes a bare key:
// no console row, a row of another value, of another network, of another door, or one already used is refused, and
// nothing changes.
func TestThePolicyDoorsTakeNoBareKey(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	db := runtimeDB(t, owner)
	sepolia := seedPolicyNetwork(t, owner, "eip155", "11155111", string(models.EthereumTestnetSepolia), 12).String()
	const fee = `{"maximum_gas_limit":200000,"maximum_fee_per_gas_atomic":"1","maximum_total_fee_atomic":"1",` +
		`"change_reason":"cap"}`
	const count = `{"required_confirmation_count":1,"change_reason":"faster"}`
	handler := NewHandler(repositories.NewRepositories(db), nil, 0, config.ModeMainnet)
	call := func(door, body string) error {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/networks/"+sepolia+"/"+door, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.SetPathValue("network_id", sepolia)
		request = testutil.AsAPIKey(t, request, "leaked-key")
		if door == "fee-policy" {
			return NewFeePolicyHandler(db).SetFeePolicy(httptest.NewRecorder(), request)
		}
		return handler.SetConfirmationPolicy(httptest.NewRecorder(), request)
	}
	row := func(action, target, body string) string {
		var after map[string]any
		if err := json.Unmarshal([]byte(body), &after); err != nil {
			t.Fatal(err)
		}
		event := testutil.ConsoleAuditEvent(t, owner, action, "blockchain", target, after)
		return strings.Replace(body, "{", `{"console_audit_event_id":"`+event.String()+`",`, 1)
	}
	for _, door := range []struct{ path, action, body, other string }{
		{"fee-policy", "admin_console.fee_policy.configure", fee, strings.Replace(fee, `"1",`, `"2",`, 1)},
		{"confirmation-policy", "admin_console.confirmation_policy.configure", count, strings.Replace(count, "1", "2", 1)},
	} {
		for name, body := range map[string]string{
			"no console row":     door.body,
			"another value's":    strings.Replace(row(door.action, sepolia, door.other), door.other[1:], door.body[1:], 1),
			"another network's":  row(door.action, uuid.NewString(), door.body),
			"another door's row": row("admin_console.blockchains.configure", sepolia, door.body),
		} {
			t.Run(door.path+" "+name, func(t *testing.T) {
				requireRefusal(t, call(door.path, body), apperr.Invalid, "console")
			})
		}
		used := row(door.action, sepolia, door.body)
		if err := call(door.path, used); err != nil {
			t.Fatalf("%s with the console's own row: %v", door.path, err)
		}
		// Back to the other value, so the first row asks for a change again.
		if err := call(door.path, row(door.action, sepolia, door.other)); err != nil {
			t.Fatalf("%s back: %v", door.path, err)
		}
		requireRefusal(t, call(door.path, used), apperr.Invalid, "already used")
	}
	var changes int64
	if err := owner.Raw(`SELECT count(*) FROM audit_events WHERE action IN ('fee_policy.configure',
		'confirmation_policy.configure') AND actor_id = 'owner@example.test'
		AND metadata->>'api_key' = 'operator:leaked-key'`).Scan(&changes).Error; err != nil || changes != 4 {
		t.Fatalf("%d changes name the person and the key (%v), want the four the console's rows allowed", changes, err)
	}
}

// As the runtime role, the door writes the next revision with its audit event; the newest one is what a start reads.
func TestTheFeePolicyDoorWritesTheNextRevision(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	db := runtimeDB(t, owner)
	network := seedPolicyNetwork(t, owner, "eip155", "11155111", string(models.EthereumTestnetSepolia), 12)
	id := network.String()
	ceilings := `"maximum_gas_limit":200000,"maximum_fee_per_gas_atomic":"50000000000","maximum_total_fee_atomic":"5000000000000000"`

	first, err := setFeePolicy(t, owner, db, id, `{`+ceilings+`,"base_fee_headroom_bps":15000,"change_reason":"OP-stack overruns"}`)
	if err != nil {
		t.Fatalf("set the first revision: %v", err)
	}
	if first.Revision != 1 || first.PreviousRevision != 0 || first.BaseFeeHeadroomBPS != 15_000 ||
		first.GasHeadroomBPS != evmoutbound.DefaultGasHeadroomBPS || first.Status != "pending_restart" {
		t.Fatalf("first revision = %+v, want 1 with the given base fee headroom and the default rest", first)
	}
	// Ceilings alone keep the estimation the newest revision tuned.
	second, err := setFeePolicy(t, owner, db, id, `{"maximum_gas_limit":300000,"maximum_fee_per_gas_atomic":"60000000000",`+
		`"maximum_total_fee_atomic":"9000000000000000","change_reason":"a spike"}`)
	if err != nil {
		t.Fatalf("set the second revision: %v", err)
	}
	if second.Revision != 2 || second.PreviousRevision != 1 || second.BaseFeeHeadroomBPS != 15_000 ||
		second.MaximumGasLimit != 300_000 || second.MaximumFeePerGasAtomic != "60000000000" ||
		second.MaximumTotalFeeAtomic != "9000000000000000" {
		t.Fatalf("second revision = %+v, want 2 at the new ceilings with 15000 kept", second)
	}
	newest, _, err := evmoutbound.NewestPolicies(context.Background(), db, []uuid.UUID{network})
	if err != nil {
		t.Fatal(err)
	}
	if got := newest[network]; got.Revision != 2 || got.Policy.MaximumTotalFeeAtomic.String() != "9000000000000000" {
		t.Fatalf("the newest revision reads %+v, want 2", got)
	}
	rows := doorAuditRows(t, owner, "fee_policy.configure", id)
	if len(rows) != 2 || rows[1].ActorID != "owner@example.test" ||
		!strings.Contains(rows[1].Before, `"maximum_total_fee_atomic": "5000000000000000"`) ||
		!strings.Contains(rows[1].After, `"maximum_total_fee_atomic": "9000000000000000"`) ||
		!strings.Contains(rows[1].After, `"change_reason": "a spike"`) {
		t.Fatalf("audit rows %+v, want both changes by the console row's person, the second from 5e15 to 9e15", rows)
	}

	// The same limits again change nothing and leave no row.
	_, err = setFeePolicy(t, owner, db, id, `{"maximum_gas_limit":300000,"maximum_fee_per_gas_atomic":"60000000000",`+
		`"maximum_total_fee_atomic":"9000000000000000","change_reason":"again"}`)
	requireRefusal(t, err, apperr.Conflict, "revision 2 already sets these limits")
	if rows := doorAuditRows(t, owner, "fee_policy.configure", id); len(rows) != 2 {
		t.Fatalf("a refused change left %d audit rows, want 2", len(rows))
	}
}

func TestTheFeePolicyDoorRefusesWhatCannotPrice(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	db := runtimeDB(t, owner)
	sepolia := seedPolicyNetwork(t, owner, "eip155", "11155111", string(models.EthereumTestnetSepolia), 12).String()
	tron := seedPolicyNetwork(t, owner, "tron", "0x2b6653dc", string(models.TronTestnetNile), 19).String()
	valid := `"maximum_gas_limit":200000,"maximum_fee_per_gas_atomic":"1","maximum_total_fee_atomic":"1"`
	for _, tc := range []struct {
		name, network, body string
		kind                apperr.Kind
		want                string
	}{
		{"no reason", sepolia, `{` + valid + `}`, apperr.Invalid, "change_reason must be 1 to 200 printable characters"},
		// The database refused a NUL with a 500; the rest reached the revision and the console as sent.
		{"a reason with a NUL", sepolia, `{` + valid + `,"change_reason":"a\u0000b"}`, apperr.Invalid, "change_reason must be"},
		{"a reason with an escape", sepolia, `{` + valid + `,"change_reason":"\u001b[31mred"}`, apperr.Invalid,
			"change_reason must be"},
		{"a reason with a bidi override", sepolia, `{` + valid + `,"change_reason":"\u202eevil"}`, apperr.Invalid,
			"change_reason must be"},
		{"a reason past 200 characters", sepolia, `{` + valid + `,"change_reason":"` + strings.Repeat("r", 201) + `"}`,
			apperr.Invalid, "change_reason must be"},
		{"no gas ceiling", sepolia, `{"maximum_fee_per_gas_atomic":"1","maximum_total_fee_atomic":"1","change_reason":"x"}`,
			apperr.Invalid, "maximum_gas_limit must be"},
		{"a gas ceiling past int64", sepolia, `{"maximum_gas_limit":9223372036854775808,"maximum_fee_per_gas_atomic":"1",` +
			`"maximum_total_fee_atomic":"1","change_reason":"x"}`, apperr.Invalid, "maximum_gas_limit must be"},
		{"a zero fee ceiling", sepolia, `{"maximum_gas_limit":1,"maximum_fee_per_gas_atomic":"0","maximum_total_fee_atomic":"1",` +
			`"change_reason":"x"}`, apperr.Invalid, "maximum_fee_per_gas_atomic must be"},
		{"a fee ceiling as a number", sepolia, `{"maximum_gas_limit":1,"maximum_fee_per_gas_atomic":1,"maximum_total_fee_atomic":"1",` +
			`"change_reason":"x"}`, apperr.Invalid, "invalid request body"},
		{"a total past uint256", sepolia, `{"maximum_gas_limit":1,"maximum_fee_per_gas_atomic":"1","maximum_total_fee_atomic":"` +
			new(big.Int).Lsh(big.NewInt(1), 256).String() + `","change_reason":"x"}`, apperr.Invalid, "maximum_total_fee_atomic must be"},
		{"a multiplier below 1x", sepolia, `{` + valid + `,"gas_headroom_bps":9999,"change_reason":"x"}`,
			apperr.Invalid, "each fee multiplier is 10000 to 100000"},
		{"slow above normal", sepolia, `{` + valid + `,"slow_fee_multiplier_bps":13000,"change_reason":"x"}`,
			apperr.Invalid, "slow <= normal <= fast"},
		{"a network that is not EVM", tron, `{` + valid + `,"change_reason":"x"}`, apperr.NotFound, "no EVM network"},
		{"no network", uuid.NewString(), `{` + valid + `,"change_reason":"x"}`, apperr.NotFound, "no EVM network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := setFeePolicy(t, owner, db, tc.network, tc.body)
			requireRefusal(t, err, tc.kind, tc.want)
		})
	}
	var revisions int64
	if err := owner.Raw(`SELECT count(*) FROM evm_fee_policies`).Scan(&revisions).Error; err != nil || revisions != 0 {
		t.Fatalf("refusals wrote %d revisions (%v)", revisions, err)
	}
}

// A revision is never changed or removed, and a revision another writer took is refused, never written twice.
func TestFeePolicyRevisionsAreImmutable(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	network := seedPolicyNetwork(t, owner, "eip155", "11155111", string(models.EthereumTestnetSepolia), 12)
	policy, _ := evmoutbound.DefaultPolicy(11155111)
	if _, err := evmoutbound.WritePolicyRevision(owner, network, 0, policy, "test", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := evmoutbound.WritePolicyRevision(owner, network, 0, policy, "test", "first again"); !errors.Is(err,
		evmoutbound.ErrPolicyRevisionTaken) {
		t.Fatalf("a taken revision = %v, want ErrPolicyRevisionTaken", err)
	}
	for _, statement := range []string{
		`UPDATE evm_fee_policies SET maximum_gas_limit = 1 WHERE blockchain_id = ?`,
		`DELETE FROM evm_fee_policies WHERE blockchain_id = ?`,
	} {
		if err := owner.Exec(statement, network).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("%s = %v, want the immutability refusal", statement, err)
		}
	}
}
