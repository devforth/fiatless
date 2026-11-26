package publicapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

const (
	boundTron   = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	derivedTron = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
)

// A bound Tron network, with no other row the door reads.
func seedBoundNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coin, chain, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Tronix', 'TRX', true)`,
		coin, "trx-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chain, "tron-"+suffix, coin)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'binding test', 'TRX', ?)`, network, chain, string(models.TronTestnetNile))
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', now(), 'application:first-start', 'initial', now())`,
		network, boundTron)
	return network
}

func derivedHalt(network uuid.UUID, address string) provisioning.TreasuryHalt {
	return provisioning.TreasuryHalt{BlockchainID: network, Bound: boundTron, Derived: address,
		Configured: provisioning.SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 195,
			MainAddress: address, MainDerivationPath: "m/44'/195'/1'/0/0"},
		Reason: errors.New("main address differs")}
}

func listBindings(t *testing.T, handler *TreasuryBindingHandler) map[uuid.UUID]treasuryBinding {
	t.Helper()
	response := execute(t, handler.List,
		withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/admin/treasury-bindings", nil)))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list = %d %s", response.Code, response.Body)
	}
	var body treasuryBindingsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	byNetwork := map[uuid.UUID]treasuryBinding{}
	for _, binding := range body.Networks {
		byNetwork[binding.NetworkID] = binding
	}
	return byNetwork
}

// A network runs bound, halts on another seed's treasury, and waits for its restart once the binding is that one.
func TestTheBindingsNameEachNetworksStateAgainstThisSeed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	running, halted, rebound := seedBoundNetwork(t, db), seedBoundNetwork(t, db), seedBoundNetwork(t, db)
	halts := []provisioning.TreasuryHalt{derivedHalt(halted, derivedTron), derivedHalt(rebound, boundTron)}
	handler := NewTreasuryBindingHandler(db, func() []provisioning.TreasuryHalt { return halts })
	got := listBindings(t, handler)
	derived := func(binding treasuryBinding) string {
		if binding.DerivedAddress == nil {
			return "<nil>"
		}
		return *binding.DerivedAddress
	}
	for network, want := range map[uuid.UUID]string{
		running: "bound " + boundTron + " <nil>",
		halted:  "halted " + boundTron + " " + derivedTron,
		rebound: "restart_pending " + boundTron + " " + boundTron,
	} {
		binding, ok := got[network]
		if !ok || binding.State+" "+binding.BoundAddress+" "+derived(binding) != want || binding.LastRebind != nil {
			t.Fatalf("network %s = %+v, want %s", network, binding, want)
		}
	}
}

func rebindRequest(t *testing.T, network string, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/treasury-bindings/"+network+"/rebind",
		strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("id", network)
	return withPublicAPIPrincipal(t, request)
}

// A refusal is the shared envelope with its reason as the code; a request the door cannot read is a 400 or a 404.
func TestTheRebindDoorAnswersEachRefusalByItsCode(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := seedBoundNetwork(t, db)
	consoleRow := func(typed string) uuid.UUID {
		id := uuid.New()
		testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
			testutil.MustExec(t, admin, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state)
				VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.rebind', 'blockchain', ?,
				        jsonb_build_object('typed_suffix', ?::text, 'reason', 'wrong seed at first start'))`,
				id, network.String(), typed)
		})
		return id
	}
	body := func(typed string, event uuid.UUID) string {
		return `{"typed_suffix":"` + typed + `","reason":"wrong seed at first start","console_audit_event_id":"` +
			event.String() + `"}`
	}
	halts := []provisioning.TreasuryHalt{}
	handler := NewTreasuryBindingHandler(db, func() []provisioning.TreasuryHalt { return halts })

	notHalted := execute(t, handler.Rebind, rebindRequest(t, network.String(), body("89ujio", consoleRow("89ujio"))))
	halts = append(halts, derivedHalt(network, derivedTron))
	mismatch := execute(t, handler.Rebind, rebindRequest(t, network.String(), body("5wYjU7", consoleRow("5wYjU7"))))
	for response, code := range map[*httptest.ResponseRecorder]string{
		notHalted: "network_not_halted", mismatch: "typed_suffix_mismatch",
	} {
		var refused rebindConflict
		if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &refused) != nil ||
			refused.Error.Code != code || refused.RequestID != "public-api-test" {
			t.Fatalf("want %s: %d %s", code, response.Code, response.Body)
		}
	}
	assertCodedError(t, execute(t, handler.Rebind, rebindRequest(t, network.String(),
		`{"typed_suffix":"89ujio","reason":"x"}`)), http.StatusBadRequest, "invalid_request", "public-api-test")
	unknown := uuid.New()
	assertCodedError(t, execute(t, handler.Rebind, rebindRequest(t, unknown.String(), body("89ujio", consoleRow("89ujio")))),
		http.StatusNotFound, "resource_not_found", "public-api-test")
	if got := listBindings(t, handler)[network]; got.State != "halted" || got.BoundAddress != boundTron {
		t.Fatalf("refusals changed the binding: %+v", got)
	}
}
