package publicapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The store builds the 201 and 202 bodies and computes waiting_reason, so only a real database can show them to the spec.
func TestStoreBuiltBodiesMatchTheSpec(t *testing.T) {
	ctx := context.Background()
	owner := testutil.NewPostgresDB(t)
	network := chainids.GetBitcoinBlockchainID(models.BitcoinSignet)
	if err := builtins.Seed(ctx, repositories.NewRepositories(owner)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	if err := provisioning.Seed(ctx, owner, []provisioning.Network{{
		BlockchainID: network, Namespace: bitcoinruntime.Namespace, Reference: bitcoinruntime.SignetReference,
		NativeDecimals: bitcoinruntime.NativeDecimals, RequiredConfirmations: 6,
		ProvisioningReason: "canonical Bitcoin provisioning", VerificationSource: "provisioning:bitcoin",
	}}, ""); err != nil {
		t.Fatalf("provision signet: %v", err)
	}
	var assetID string
	if err := owner.Raw(`SELECT id::text FROM chain_assets WHERE blockchain_id = ? AND asset_key = 'native'`, network).
		Scan(&assetID).Error; err != nil || assetID == "" {
		t.Fatalf("read the native asset: id=%q err=%v", assetID, err)
	}

	// The API runs as the runtime role, and so does a payout lane naming why a payout waits.
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open runtime database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{network},
		map[uuid.UUID]repositories.DepositAddressSource{network: {
			AddressType: "p2tr", Create: testutil.DepositAddresses(network, "tb1pstorebody"),
		}},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: network, Standard: models.AssetStandardNative,
			DepositEnabled: true, WithdrawalEnabled: true,
		}})
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestHandler(store)

	create := func(operationID string, call apiHandler, path, key, body string, want int) map[string]any {
		t.Helper()
		request := jsonRequest(http.MethodPost, path, body, true)
		request.Header.Set("Idempotency-Key", key)
		response := execute(t, call, withPublicAPIPrincipal(t, request))
		if response.Code != want {
			t.Fatalf("%s: status=%d body=%s, want %d", operationID, response.Code, response.Body.String(), want)
		}
		assertMatchesSpec(t, operationID, response.Code, response.Body.Bytes())
		return decodeJSONDocument(t, response)
	}
	wallet := create("createWallet", handler.CreateWallet, "/api/v1/wallets", "signup-8842",
		fmt.Sprintf(`{"network":%q,"external_id":"8842","assets":[%q]}`, network, assetID), http.StatusCreated)
	walletID := uuid.MustParse(wallet["id"].(string))
	shown := execute(t, handler.GetWallet, withPublicAPIPrincipal(t,
		pathRequest(http.MethodGet, "/api/v1/wallets/"+walletID.String(), walletID)))
	assertMatchesSpec(t, "getWallet", shown.Code, shown.Body.Bytes())
	if got := decodeJSONDocument(t, shown); fmt.Sprint(got) != fmt.Sprint(wallet) {
		t.Fatalf("getWallet answers %v, createWallet answered %v: a replay and a read must agree", got, wallet)
	}
	payout := create("createPayout", handler.CreateWithdrawal, "/api/v1/payouts", "payout-8842",
		fmt.Sprintf(`{"asset":%q,"amount":"0.1","destination":{"address":%q},"fee_policy":"normal",`+
			`"external_id":"payout-8842"}`,
			assetID, testBitcoinSignetP2WPKH), http.StatusAccepted)
	if payout["waiting_reason"] != nil {
		t.Fatalf("a new payout waits for %v", payout["waiting_reason"])
	}
	payoutID := uuid.MustParse(payout["id"].(string))
	// The default fee_policy is the one hashed: a retry under the same key that leaves it out replays, never a 409.
	if again := create("createPayout", handler.CreateWithdrawal, "/api/v1/payouts", "payout-8842",
		fmt.Sprintf(`{"network":"bitcoin","asset":"btc","amount":"0.100","destination":{"address":%q},`+
			`"external_id":"payout-8842"}`, testBitcoinSignetP2WPKH), http.StatusAccepted); again["id"] != payout["id"] {
		t.Fatalf("a retry without the default fee_policy answered %v, want the first payout %v", again["id"], payout["id"])
	}

	waitingReason := func() any {
		t.Helper()
		request := pathRequest(http.MethodGet, "/api/v1/payouts/"+payoutID.String(), payoutID)
		response := execute(t, handler.GetWithdrawal, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusOK {
			t.Fatalf("getPayout: status=%d body=%s", response.Code, response.Body.String())
		}
		assertMatchesSpec(t, "getPayout", response.Code, response.Body.Bytes())
		document := decodeJSONDocument(t, response)
		if document["status"] != "queued" {
			t.Fatalf("payout status = %v, want queued", document["status"])
		}
		return document["waiting_reason"]
	}
	requireWaiting := func(stage string, want any) {
		t.Helper()
		if reason := waitingReason(); reason != want {
			t.Fatalf("%s: the payout waits for %v, want %v", stage, reason, want)
		}
	}
	// A payout lane hands the claim back under code, to be tried again after delay.
	handBack := func(code, delay string) {
		t.Helper()
		result := runtime.Exec(`
			UPDATE withdrawals
			   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp(),
			       next_attempt_at = clock_timestamp() + ?::interval
			 WHERE id = ? AND status = 'queued'`, code, delay, payoutID)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("record %s: rows=%d err=%v", code, result.RowsAffected, result.Error)
		}
	}

	requireWaiting("nothing scans the network yet", "network_unavailable")
	block := uuid.New()
	hash := strings.Repeat("a", 64)
	testutil.MustExec(t, owner, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, status, parent_hash, block_time)
		VALUES (?, ?, 0, ?, 'canonical', 'fixture-parent', now())`, block, network, hash)
	testutil.MustExec(t, owner, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag,
			created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, 1, ?, ?, 1, 1, 0, ?, now(), now(), false, 0, now(), now())`,
		network, bitcoin.Stream, block, hash, hash)
	requireWaiting("an untouched payout", nil)

	// Another payout signing on a network that is not EVM holds no treasury lane: those lanes do not take turns.
	testutil.MustExec(t, owner, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'bip86', 1, 'tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7',
		          'm/86h/1h/0h/0/0', now(), 'test', 'fixture')`, network)
	other := create("createPayout", handler.CreateWithdrawal, "/api/v1/payouts", "payout-8843",
		fmt.Sprintf(`{"asset":%q,"amount":"0.2","destination":{"address":%q},"fee_policy":"normal",`+
			`"external_id":"payout-8843"}`,
			assetID, testBitcoinSignetP2WPKH), http.StatusAccepted)
	testutil.MustExec(t, owner, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'another-lane',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, other["id"])
	requireWaiting("beside another payout signing", nil)

	// A payout names its network and asset by code too, and a Bitcoin payout shows no fee_policy.
	if other["network"] != "bitcoin" || other["asset"] != "btc" || other["fee_policy"] != nil {
		t.Fatalf("the payout's codes and fee_policy = %v, %v, %v", other["network"], other["asset"], other["fee_policy"])
	}
	// A repeat by its external_id, with no key, answers with the payout as it is now: signing, not queued.
	repeat := jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"network":"bitcoin","asset":"btc",`+
		`"amount":"0.2","destination":{"address":%q},"external_id":"payout-8843"}`, testBitcoinSignetP2WPKH), false)
	repeated := execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, repeat))
	assertMatchesSpec(t, "createPayout", repeated.Code, repeated.Body.Bytes())
	if now := decodeJSONDocument(t, repeated); repeated.Code != http.StatusAccepted || now["id"] != other["id"] ||
		now["status"] != "signing" || repeated.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a repeat by external_id answered %d %s, want the payout signing as it is now", repeated.Code,
			repeated.Body.String())
	}
	// Both payouts are listed, the newest first, by page, and a filter finds the one an external_id names.
	list := func(query string) map[string]any {
		t.Helper()
		response := execute(t, handler.ListWithdrawals, withPublicAPIPrincipal(t,
			httptest.NewRequest(http.MethodGet, "/api/v1/payouts"+query, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("listPayouts%s: status=%d body=%s", query, response.Code, response.Body.String())
		}
		assertMatchesSpec(t, "listPayouts", response.Code, response.Body.Bytes())
		return decodeJSONDocument(t, response)
	}
	first := list("?limit=1")
	cursor, _ := first["next_cursor"].(string)
	second := list("?limit=1&cursor=" + url.QueryEscape(cursor))
	ids := func(page map[string]any) []any {
		var found []any
		for _, row := range page["data"].([]any) {
			found = append(found, row.(map[string]any)["id"])
		}
		return found
	}
	if fmt.Sprint(ids(first), ids(second)) != fmt.Sprint([]any{other["id"]}, []any{payout["id"]}) ||
		second["next_cursor"] != nil {
		t.Fatalf("the pages list %v then %v (next %v), want the newer payout then the older", ids(first), ids(second),
			second["next_cursor"])
	}
	hourAgo, hourOn := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	for query, want := range map[string][]any{
		"?external_id=payout-8843":                           {other["id"]},
		"?status=signing&network=bitcoin":                    {other["id"]},
		"?status=queued&asset=btc":                           {payout["id"]},
		"?status=confirmed":                                  nil,
		"?external_id=payout-8843&status=queued":             nil,
		"?created_from=" + hourAgo + "&created_to=" + hourOn: {other["id"], payout["id"]},
		"?created_from=" + hourOn:                            nil,
		"?created_to=" + hourAgo:                             nil,
	} {
		if got := ids(list(query)); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("listPayouts%s lists %v, want %v", query, got, want)
		}
	}

	for _, code := range []string{models.WithdrawalHeldBackReserve, models.WithdrawalHeldBackRentExempt, models.WithdrawalHeldBackFunds} {
		handBack(code, "0 seconds")
		requireWaiting(code, "treasury_underfunded")
	}
	// Every code the live schema refunds the attempt for: a hand-back no delivery caused, so a new one is named too.
	var refunded []string
	if err := owner.Raw(`SELECT code FROM withdrawal_refund_codes ORDER BY code`).Scan(&refunded).Error; err != nil {
		t.Fatalf("read the refunded codes: %v", err)
	}
	if len(refunded) < 10 {
		t.Fatalf("read %d refunded codes from withdrawal_refund_codes, want its whole list", len(refunded))
	}
	for _, code := range refunded {
		want := "network_unavailable"
		switch code {
		case "ledger_account_frozen":
			want = "reorg_in_progress"
		case models.WithdrawalHeldBackFunds: // a Tron claim that lost a treasury race
			want = "treasury_underfunded"
		}
		handBack(code, "1 minute")
		requireWaiting(code, want)
	}
	handBack("signing_failed", "1 minute")
	requireWaiting("an attempt that failed", "retry_scheduled")
	handBack("signing_failed", "0 seconds")
	requireWaiting("an attempt that failed, due again", nil)

	// A Tron or EVM lane names the wait once per asset: above what the treasury funds, within what the ledger covers,
	// from a reading under 5 minutes old.
	headroom := func(fundable, covered, age string) {
		t.Helper()
		testutil.MustExec(t, owner, `
			INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered, read_at)
			VALUES (?, ?, ?::numeric, ?::numeric, clock_timestamp() - ?::interval)
			ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
			   SET fundable = EXCLUDED.fundable, covered = EXCLUDED.covered, read_at = EXCLUDED.read_at`,
			network, assetID, fundable, covered, age)
	}
	for _, read := range []struct {
		stage, fundable, covered, age string
		want                          any
	}{
		{"a treasury one satoshi short", "0.09999999", "0.1", "0 seconds", "treasury_underfunded"},
		{"a treasury that funds it exactly", "0.1", "1", "0 seconds", nil},
		{"a ledger one satoshi short", "0", "0.09999999", "0 seconds", nil},
		{"a reading almost 5 minutes old", "0", "1", "4 minutes 50 seconds", "treasury_underfunded"},
		{"a reading over 5 minutes old", "0", "1", "5 minutes 1 second", nil},
		{"a fresh reading", "0", "1", "0 seconds", "treasury_underfunded"},
	} {
		headroom(read.fundable, read.covered, read.age)
		requireWaiting(read.stage, read.want)
	}

	// What stops the claim now outranks what the lane last recorded.
	handBack(models.WithdrawalHeldBackFunds, "0 seconds")
	for _, unhealthy := range testutil.UnhealthyCheckpoints {
		testutil.SetCheckpoint(t, owner, network, bitcoin.Stream, unhealthy.Set)
		requireWaiting(unhealthy.Name, "network_unavailable")
		testutil.SetCheckpoint(t, owner, network, bitcoin.Stream, testutil.HealthyCheckpoint)
	}
	testutil.SetCheckpoint(t, owner, network, bitcoin.Stream,
		`last_successful_scan_at = clock_timestamp() - interval '11 minutes'`)
	requireWaiting("a scanner no process steps", "network_unavailable")
	testutil.SetCheckpoint(t, owner, network, bitcoin.Stream,
		`last_successful_scan_at = clock_timestamp() - interval '9 minutes'`)
	requireWaiting("a scanner that stepped 9 minutes ago", "treasury_underfunded")

	testutil.MustExec(t, owner, `
		INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, ?, 1, 0)`, network, "0x"+strings.Repeat("b", 40))
	requireWaiting("an outside treasury nonce", "treasury_nonce_drift")
	// Left open: a reorg and a set-aside still outrank it.
	testutil.OpenRecoveryHold(t, owner)
	requireWaiting("an open recovery", "network_unavailable")
	testutil.MustExec(t, owner, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, status_reason_code)
		VALUES (gen_random_uuid(), ?, ?, 'frozen', 'canonical_chain_reorg')
		ON CONFLICT (chain_asset_id) DO UPDATE
		   SET status = 'frozen', status_reason_code = 'canonical_chain_reorg', updated_at = clock_timestamp()`,
		network, assetID)
	requireWaiting("a reorg's frozen account", "reorg_in_progress")
	for range quarantine.Threshold {
		if err := quarantine.Fail(runtime, quarantine.Item{
			Lane: quarantine.Payout, ID: payoutID, BlockchainID: network,
		}, "payout_claim_refused"); err != nil {
			t.Fatal(err)
		}
	}
	requireWaiting("a payout its lane set aside", "needs_operator")
}
