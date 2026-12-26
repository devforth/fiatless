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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	boundTron   = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	derivedTron = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
	// seedBoundNetwork's network as listNetworks names it: its stored name, then its test network's own.
	boundName = "binding test Nile"
)

// A bound Tron network, with no other row the door reads.
func seedBoundNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coin, chain, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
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
		// Only a halted network says what starting it over removes.
		if (binding.StartOver != nil) != (network == halted) {
			t.Fatalf("network %s start_over = %+v", network, binding.StartOver)
		}
	}
	// The name listNetworks shows, the one a person types back.
	if preview := got[halted].StartOver; preview.Reason != "seed_changed" || preview.NetworkName != boundName ||
		preview.CustomerAddresses != 0 || preview.InFlight != 0 || len(preview.Assets) != 0 {
		t.Fatalf("an empty halted network's preview = %+v", preview)
	}
}

// What starting over removes, a merchant's payouts and the install's own moves apart.
func TestTheStartOverPreviewCountsPayoutsAndInternalMovesApart(t *testing.T) {
	f := testutil.SeedKindFixture(t)
	if _, _, err := f.InsertPair(f.Wallet, f.Address); err != nil {
		t.Fatal(err)
	}
	f.MustInsert(t, f.Payout())
	handler := NewTreasuryBindingHandler(f.DB, func() []provisioning.TreasuryHalt {
		return []provisioning.TreasuryHalt{derivedHalt(f.Network.BlockchainID, derivedTron)}
	})
	preview := listBindings(t, handler)[f.Network.BlockchainID].StartOver
	if preview == nil || preview.Payouts != 1 || preview.Sweeps != 2 || preview.InFlight != 3 {
		t.Fatalf("a payout, a sweep and its gas top-up preview as %+v, want 1 payout, 2 sweeps and 3 in flight", preview)
	}
}

// A bound network may start over only when its node lost the chain it was read on; a halted one always may.
func TestAStartOverIsOfferedToAHaltedOrAResetNetwork(t *testing.T) {
	for _, c := range []struct {
		state string
		reset bool
		want  string
	}{
		{bindingBound, false, ""}, {bindingBound, true, "chain_reset"}, {bindingHalted, false, "seed_changed"},
		{bindingHalted, true, "seed_changed"}, {bindingPendingRestart, false, ""},
	} {
		if got := startOverReason(c.state, c.reset); got != c.want {
			t.Errorf("%s, reset %v: %q, want %q", c.state, c.reset, got, c.want)
		}
	}
}

// A reset network started over has no scanner until the api restarts: this process says so, a restarted one does not.
func TestAResetNetworkStartedOverWaitsForTheApisRestart(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := seedBoundNetwork(t, db)
	block, hash := uuid.New(), strings.Repeat("ab", 32)
	testutil.MustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, content_hash, created_by,
			activated_at, created_at)
		VALUES (?, 1, '[]'::jsonb, 'sha256:reset-network', 'reset-network-test', clock_timestamp(), clock_timestamp())`,
		network)
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 40, ?, ?, now(), 'canonical')`, block, network, hash, strings.Repeat("cd", 32))
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error, created_at,
			updated_at)
		VALUES (gen_random_uuid(), ?, 'live:tron:canonical:v1', 1, 1, 41, ?, ?, 40, ?, now(), now(), true, 0,
		        clock_timestamp(), ?, 'the node lost the chain', now(), now())`,
		network, block, hash, hash, scan.NodeHeadBelowCheckpoint)
	noHalts := func() []provisioning.TreasuryHalt { return nil }
	handler := NewTreasuryBindingHandler(db, noHalts)
	if got := listBindings(t, handler)[network]; got.State != "bound" || got.StartOver == nil ||
		got.StartOver.Reason != "chain_reset" {
		t.Fatalf("a reset network = %+v", got)
	}
	event := uuid.New()
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		testutil.MustExec(t, admin, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state)
			VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.start_over', 'blockchain', ?,
			        jsonb_build_object('typed_name', ?::text, 'reason', 'the testnet was reset'))`,
			event, network.String(), boundName)
	})
	started := execute(t, handler.StartOver, rebindRequest(t, network.String(),
		`{"typed_name":"`+boundName+`","reason":"the testnet was reset","console_audit_event_id":"`+event.String()+`"}`))
	if started.Code != http.StatusOK {
		t.Fatalf("start over = %d %s", started.Code, started.Body)
	}
	if got := listBindings(t, handler)[network]; got.State != "restart_pending" || got.StartOver != nil {
		t.Fatalf("started over, before the restart: %+v", got)
	}
	if got := listBindings(t, NewTreasuryBindingHandler(db, noHalts))[network]; got.State != "bound" ||
		got.StartOver != nil {
		t.Fatalf("after the restart: %+v", got)
	}
}

func rebindRequest(t *testing.T, network string, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/treasury-bindings/"+network+"/start-over",
		strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.SetPathValue("id", network)
	return withPublicAPIPrincipal(t, request)
}

// A refusal is the shared envelope with its reason as the code; a request the door cannot read is a 400 or a 404.
func TestTheStartOverDoorAnswersEachRefusalByItsCode(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := seedBoundNetwork(t, db)
	consoleRow := func(typed string) uuid.UUID {
		id := uuid.New()
		testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
			testutil.MustExec(t, admin, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state)
				VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.start_over', 'blockchain', ?,
				        jsonb_build_object('typed_name', ?::text, 'reason', 'wrong seed at first start'))`,
				id, network.String(), typed)
		})
		return id
	}
	body := func(typed string, event uuid.UUID) string {
		return `{"typed_name":"` + typed + `","reason":"wrong seed at first start","console_audit_event_id":"` +
			event.String() + `"}`
	}
	halts := []provisioning.TreasuryHalt{}
	handler := NewTreasuryBindingHandler(db, func() []provisioning.TreasuryHalt { return halts })

	notHalted := execute(t, handler.StartOver, rebindRequest(t, network.String(),
		body(boundName, consoleRow(boundName))))
	halts = append(halts, derivedHalt(network, derivedTron))
	// The stored name without its test network's own is a name the list never shows.
	mismatch := execute(t, handler.StartOver, rebindRequest(t, network.String(),
		body("binding test", consoleRow("binding test"))))
	// A block of the network that a table outside the purge references: its code, never a 500.
	block := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 40, ?, ?, now(), 'canonical')`, block, network, strings.Repeat("ab", 32), strings.Repeat("cd", 32))
	testutil.MustExec(t, db, `CREATE SCHEMA elsewhere`)
	testutil.MustExec(t, db, `CREATE TABLE elsewhere.kept (block_id uuid REFERENCES public.chain_blocks (id))`)
	testutil.MustExec(t, db, `INSERT INTO elsewhere.kept VALUES (?)`, block)
	referenced := execute(t, handler.StartOver, rebindRequest(t, network.String(),
		body(boundName, consoleRow(boundName))))
	if !strings.Contains(referenced.Body.String(), "chain_blocks") {
		t.Fatalf("a refused purge names no table: %s", referenced.Body)
	}
	for response, code := range map[*httptest.ResponseRecorder]string{
		notHalted: "network_not_halted", mismatch: "typed_name_mismatch", referenced: "rows_still_referenced",
	} {
		var refused refusalBody
		if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &refused) != nil ||
			refused.Error.Code != code || refused.RequestID != "public-api-test" {
			t.Fatalf("want %s: %d %s", code, response.Code, response.Body)
		}
	}
	assertCodedError(t, execute(t, handler.StartOver, rebindRequest(t, network.String(),
		`{"typed_name":"binding test","reason":"x"}`)), http.StatusBadRequest, "invalid_request", "public-api-test")
	unknown := uuid.New()
	assertCodedError(t, execute(t, handler.StartOver, rebindRequest(t, unknown.String(),
		body(boundName, consoleRow(boundName)))), http.StatusNotFound, "resource_not_found", "public-api-test")
	if got := listBindings(t, handler)[network]; got.State != "halted" || got.BoundAddress != boundTron {
		t.Fatalf("refusals changed the binding: %+v", got)
	}
}
