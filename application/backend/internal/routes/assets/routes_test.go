package assets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

const usdtNile = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"

const blockHash = "0x" + "abababababababababababababababababababababababababababababababab"

type networkFamily struct {
	chain, symbol, network, namespace, reference, stream string
	decimals                                             int
}

var (
	tronFamily = networkFamily{
		chain: "Tron", symbol: "TRX", network: string(models.TronTestnetNile),
		namespace: "tron", reference: "0x2b6653dc", stream: "live:tron:canonical:v1", decimals: 6,
	}
	solanaFamily = networkFamily{
		chain: "Solana", symbol: "SOL", network: string(models.SolanaDevnet),
		namespace: "solana", reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		stream: "live:solana:canonical:v1", decimals: 9,
	}
)

func canonicalNetwork(t *testing.T, db *gorm.DB, family networkFamily) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, ?, ?)`, coinID, strings.ToLower(family.symbol)+"-"+suffix, family.chain+" native", family.symbol)
	// The coin a listed token goes under: never the native one, whose asset is active already.
	coinCode = "token-" + suffix
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Listed token', 'TKN')`,
		uuid.New(), coinCode)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, ?, ?, ?, true)`,
		chainID, strings.ToLower(family.chain)+"-"+suffix, family.chain, family.symbol, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'token listing test', ?, ?)`,
		blockchainID, chainID, family.symbol, family.network)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: family.namespace, Reference: family.reference,
		NativeDecimals: family.decimals, RequiredConfirmations: 1,
		ProvisioningReason: "token listing test", VerificationSource: "test",
	}}, "token-listing-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}
	blockID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("cd", 32))
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, 1, 1, 2, ?, ?, 1, ?, now(), now(),
			false, 0, now(), now())`,
		uuid.New(), blockchainID, family.stream, blockID, blockHash, blockHash)
	return blockchainID, coinCode
}

type fakeDescriber struct {
	description tokenmeta.Description
	err         error
	calls       int
}

func (f *fakeDescriber) Describe(context.Context, string) (tokenmeta.Description, error) {
	f.calls++
	if f.err != nil {
		return tokenmeta.Description{}, f.err
	}
	return f.description, nil
}

type harness struct {
	db        *gorm.DB
	networkID uuid.UUID
	coin      string
	describer *fakeDescriber
	handler   *Handler
	router    *routes.Router
}

func newHarness(t *testing.T, withDescriber bool) *harness {
	t.Helper()
	return mountHarness(t, tronFamily, &fakeDescriber{description: tokenmeta.Description{
		Standard: models.AssetStandardTronTRC20, Contract: usdtNile,
		Name: "Tether USD", Symbol: "USDT", Decimals: 6,
	}}, withDescriber)
}

func mountHarness(t *testing.T, family networkFamily, describer *fakeDescriber, withDescriber bool) *harness {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	networkID, coin := canonicalNetwork(t, db, family)
	describers := map[uuid.UUID]tokenmeta.Describer{}
	if withDescriber {
		describers[networkID] = describer
	}
	router := routes.NewRouter()
	handler := NewHandler(testutil.RuntimeRoleDB(t, db), describers)
	handler.Register(router)
	return &harness{db: db, networkID: networkID, coin: coin, describer: describer, handler: handler, router: router}
}

func (h *harness) newRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	digest := sha256.Sum256([]byte("console-assets-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(
		`[{"id":"console","sha256":%q,"scopes":["admin:chains"]}]`,
		hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate("console-assets-secret")
	if !ok {
		t.Fatal("authenticate the console principal")
	}
	ctx := reqctx.WithRequestID(apiauth.WithPrincipal(request.Context(), principal), "console-assets")
	return request.WithContext(ctx)
}

// As the console sends a listing or an enable: its audit row of the body first, named in the body.
func (h *harness) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	parts := strings.Split(path, "/")
	if method == http.MethodPost && len(parts) > 4 && parts[len(parts)-1] == "assets" {
		body = testutil.ConsoleBoundBody(t, h.db, "admin_console.assets.admit", "blockchain", parts[4], body)
	} else if method == http.MethodPost && len(parts) > 6 && parts[len(parts)-1] == "enable" {
		body = testutil.ConsoleBoundBody(t, h.db, "admin_console.assets.enable", "chain_asset", parts[6], body)
	}
	return h.doBare(t, method, path, body)
}

func (h *harness) doBare(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, h.newRequest(t, method, path, body))
	decoded := map[string]any{}
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("response %d is not JSON: %s", response.Code, response.Body.String())
		}
	}
	return response.Code, decoded
}

func (h *harness) describePath(contract string) string {
	return "/api/v1/networks/" + h.networkID.String() + "/assets/describe?contract=" + contract
}

func (h *harness) admitPath() string {
	return "/api/v1/networks/" + h.networkID.String() + "/assets"
}

func (h *harness) enablePath(chainAssetID string) string {
	return h.admitPath() + "/" + chainAssetID + "/enable"
}

func (h *harness) admitBody(decimals int) string {
	return fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":%d,"reason":"merchant requested USDT"}`,
		usdtNile, h.coin, decimals)
}

func (h *harness) admit(t *testing.T) string {
	t.Helper()
	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted {
		t.Fatalf("admit status = %d, body=%v", status, body)
	}
	return body["asset_id"].(string)
}

func (h *harness) revisionCount(t *testing.T) int64 {
	t.Helper()
	var count int64
	if err := h.db.Raw(`SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		h.networkID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func (h *harness) assetCount(t *testing.T) int64 {
	t.Helper()
	var count int64
	if err := h.db.Raw(`SELECT count(*) FROM chain_assets WHERE blockchain_id = ?`,
		h.networkID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

type assetRow struct {
	State            string  `gorm:"column:state"`
	Deposit          bool    `gorm:"column:deposit_enabled"`
	Withdraw         bool    `gorm:"column:withdraw_enabled"`
	Sweep            bool    `gorm:"column:sweep_enabled"`
	VerifiedPosition *int64  `gorm:"column:verified_position"`
	Source           *string `gorm:"column:source"`
}

func (h *harness) asset(t *testing.T, chainAssetID string) assetRow {
	t.Helper()
	var found assetRow
	result := h.db.Raw(`
		SELECT state, deposit_enabled, withdraw_enabled, verified_position, verification->>'source' AS source,
		       EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
		                WHERE policy.chain_asset_id = asset.id AND policy.enabled) AS sweep_enabled
		  FROM chain_assets AS asset WHERE asset.id = ?`, chainAssetID).Scan(&found)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("load asset %s: rows=%d err=%v", chainAssetID, result.RowsAffected, result.Error)
	}
	return found
}

func (h *harness) audits(t *testing.T, action, targetID string) int64 {
	t.Helper()
	var count int64
	if err := h.db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE action = ? AND target_id = ? AND actor_id = 'owner@example.test' AND metadata->>'api_key' = 'operator:console'
		   AND metadata->>'reason' = 'merchant requested USDT'`,
		action, targetID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func expectedAssetID(networkID uuid.UUID) string {
	return provisioning.DeriveCanonicalAssetID(networkID, "tron:trc20:"+usdtNile).String()
}

func TestDescribeAnswersFromTheContract(t *testing.T) {
	h := newHarness(t, true)

	status, body := h.do(t, http.MethodGet, h.describePath(usdtNile), "")
	if status != http.StatusOK {
		t.Fatalf("describe status = %d, body=%v", status, body)
	}
	if body["network_id"] != h.networkID.String() || body["standard"] != "tron_trc20" ||
		body["contract"] != usdtNile || body["name"] != "Tether USD" || body["symbol"] != "USDT" ||
		body["decimals"] != float64(6) || body["asset_id"] != expectedAssetID(h.networkID) ||
		body["already_admitted"] != false || body["state"] != nil {
		t.Fatalf("description = %v", body)
	}
	if h.describer.calls != 1 {
		t.Fatalf("the contract was asked %d times, want 1", h.describer.calls)
	}
	if got := h.revisionCount(t); got != 1 {
		t.Fatalf("describing published a revision: %d revisions, want 1", got)
	}

	id := h.admit(t)
	status, body = h.do(t, http.MethodGet, h.describePath(usdtNile), "")
	if status != http.StatusOK || body["already_admitted"] != true ||
		body["state"] != "pending_validation" || body["asset_id"] != id {
		t.Fatalf("description after admission = %d %v", status, body)
	}
}

func TestDescribeRefusesWithAReasonAnOperatorCanActOn(t *testing.T) {
	t.Run("no describer writes nothing", func(t *testing.T) {
		h := newHarness(t, false)
		status, body := h.do(t, http.MethodGet, h.describePath(usdtNile), "")
		if status != http.StatusConflict || errorCode(body) != reasonNoDescriber {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		// XRPL has no describer, so this is the console's answer to an XRPL token.
		if message := errorMessage(body); !strings.Contains(message, "XRPL holds XRP only") {
			t.Fatalf("the refusal does not say what XRPL holds: %q", message)
		}
		if h.revisionCount(t) != 1 || h.assetCount(t) != 1 {
			t.Fatalf("a refused describe wrote: %d revisions, %d asset states",
				h.revisionCount(t), h.assetCount(t))
		}
	})
	t.Run("not a token", func(t *testing.T) {
		h := newHarness(t, true)
		h.describer.err = fmt.Errorf("%w: no contract at %s", tokenmeta.ErrNotAToken, usdtNile)
		status, body := h.do(t, http.MethodGet, h.describePath(usdtNile), "")
		if status != http.StatusConflict || errorCode(body) != reasonNotAToken {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("invalid contract", func(t *testing.T) {
		h := newHarness(t, true)
		h.describer.err = fmt.Errorf("%w: checksum", tokenmeta.ErrInvalidContract)
		status, body := h.do(t, http.MethodGet, h.describePath("nonsense"), "")
		if status != http.StatusBadRequest || !strings.Contains(errorMessage(body), "invalid contract") {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("node down is 503 and names no node", func(t *testing.T) {
		h := newHarness(t, true)
		h.describer.err = errors.New("tron node: get contract: rpc error: dial tcp 10.0.0.9:50051: connection refused")
		status, body := h.do(t, http.MethodGet, h.describePath(usdtNile), "")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%v", status, body)
		}
		if strings.Contains(fmt.Sprint(body), "10.0.0.9") {
			t.Fatalf("the response leaks the node address: %v", body)
		}
	})
	// r.URL.Query() kept the first contract and dropped the rest without a word.
	t.Run("a query it cannot read whole", func(t *testing.T) {
		h := newHarness(t, true)
		for _, query := range []string{"contract=" + usdtNile + "&contract=TXYZ", "contract=" + usdtNile + "&%zz=1",
			"contract=" + usdtNile + "&unknown=1", "contract=" + usdtNile + ";x=1"} {
			status, body := h.do(t, http.MethodGet, "/api/v1/networks/"+h.networkID.String()+"/assets/describe?"+query, "")
			if status != http.StatusBadRequest {
				t.Errorf("%s: status = %d, body=%v; want 400", query, status, body)
			}
		}
		if h.describer.calls != 0 {
			t.Fatalf("a query it could not read reached the contract %d times", h.describer.calls)
		}
	})
	t.Run("unknown network, bad id, missing contract", func(t *testing.T) {
		h := newHarness(t, true)
		status, _ := h.do(t, http.MethodGet,
			"/api/v1/networks/"+uuid.New().String()+"/assets/describe?contract="+usdtNile, "")
		if status != http.StatusNotFound {
			t.Fatalf("unknown network status = %d, want 404", status)
		}
		status, _ = h.do(t, http.MethodGet, "/api/v1/networks/not-a-uuid/assets/describe?contract="+usdtNile, "")
		if status != http.StatusBadRequest {
			t.Fatalf("bad id status = %d, want 400", status)
		}
		status, _ = h.do(t, http.MethodGet, h.describePath(""), "")
		if status != http.StatusBadRequest {
			t.Fatalf("missing contract status = %d, want 400", status)
		}
	})
}

func TestAdmitPublishesAnInertAssetTheScannerAdopts(t *testing.T) {
	h := newHarness(t, true)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted {
		t.Fatalf("admit status = %d, body=%v", status, body)
	}
	id := expectedAssetID(h.networkID)
	if body["asset_id"] != id || body["revision"] != float64(2) || body["asset_count"] != float64(2) ||
		body["already_admitted"] != false || body["status"] != "adopted" {
		t.Fatalf("admission = %v", body)
	}
	// The operator reads the token and the network as listNetworks names it, never a revision number.
	if message := body["message"].(string); !strings.HasPrefix(message, "USDT is admitted on token listing test Nile, ") ||
		!strings.Contains(message, "decodes it from its next block") || strings.Contains(message, "estart") ||
		strings.Contains(message, "evision") {
		t.Fatalf("message = %q", message)
	}
	// Admitted means decodable, not spendable.
	if asset := h.asset(t, id); asset.State != "pending_validation" ||
		asset.Deposit || asset.Withdraw || asset.Sweep {
		t.Fatalf("admitted asset = %+v, want pending_validation with every capability off", asset)
	}
	if got := h.revisionCount(t); got != 2 {
		t.Fatalf("%d revisions, want 2", got)
	}
	if got := h.audits(t, "chain_asset.admit", id); got != 1 {
		t.Fatalf("%d admit audit rows by operator:console, want 1", got)
	}

	status, body = h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusOK || body["status"] != "admitted" || body["already_admitted"] != true ||
		body["asset_id"] != id || body["revision"] != float64(2) {
		t.Fatalf("second admit = %d %v", status, body)
	}
	if message := body["message"].(string); !strings.HasPrefix(message, "USDT was already admitted on token listing test Nile;") ||
		strings.Contains(message, "evision") {
		t.Fatalf("repeat message = %q", message)
	}
	if got := h.revisionCount(t); got != 2 {
		t.Fatalf("%d revisions after a repeat admit, want 2", got)
	}
}

func TestAdmitRefusesMismatchedDecimals(t *testing.T) {
	h := newHarness(t, true)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(18))
	if status != http.StatusConflict || errorCode(body) != reasonDecimalsMismatch {
		t.Fatalf("status = %d, body=%v", status, body)
	}
	message := errorMessage(body)
	if !strings.Contains(message, "6") || !strings.Contains(message, "18") {
		t.Fatalf("the refusal does not name both values: %q", message)
	}
	if got := h.revisionCount(t); got != 1 {
		t.Fatalf("a mismatch published: %d revisions, want 1", got)
	}
	if got := h.assetCount(t); got != 1 {
		t.Fatalf("a mismatch admitted: %d asset states, want the native one only", got)
	}
}

func TestAdmitRefusesWithAReasonAnOperatorCanActOn(t *testing.T) {
	t.Run("no describer admits nothing blind", func(t *testing.T) {
		h := newHarness(t, false)
		status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
		if status != http.StatusConflict || errorCode(body) != reasonNoDescriber {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if got := h.revisionCount(t); got != 1 {
			t.Fatalf("%d revisions, want 1", got)
		}
	})
	t.Run("not a token", func(t *testing.T) {
		h := newHarness(t, true)
		h.describer.err = fmt.Errorf("%w: x", tokenmeta.ErrNotAToken)
		status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
		if status != http.StatusConflict || errorCode(body) != reasonNotAToken {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("checkpoint halted", func(t *testing.T) {
		h := newHarness(t, true)
		testutil.MustExec(t, h.db, `
			UPDATE chain_sync_checkpoints
			   SET halted_at = clock_timestamp(), halt_reason = 'test halt'
			 WHERE blockchain_id = ?`, h.networkID)
		status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
		if status != http.StatusConflict || errorCode(body) != reasonCheckpointHalted {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if got := h.revisionCount(t); got != 1 {
			t.Fatalf("%d revisions, want 1", got)
		}
	})
	// The database refused a NUL with a 500, and the unknown coin's refusal sent a long one back whole.
	t.Run("a coin that is no code or id", func(t *testing.T) {
		h := newHarness(t, true)
		for _, coin := range []string{`usdt\u0000`, `\u202etdsu`, strings.Repeat("c", 65), strings.Repeat("c", 300<<10)} {
			body := fmt.Sprintf(`{"contract":%q,"coin":"%s","decimals":6,"reason":"x"}`, usdtNile, coin)
			status, decoded := h.do(t, http.MethodPost, h.admitPath(), body)
			if message := errorMessage(decoded); status != http.StatusBadRequest ||
				!strings.HasPrefix(message, "coin must be a coin's code or id: 1-64 characters") {
				t.Fatalf("coin %.80q: status = %d, message %.200q", coin, status, message)
			}
		}
		if h.describer.calls != 0 || h.revisionCount(t) != 1 {
			t.Fatalf("a refused coin reached the contract %d times, %d revisions", h.describer.calls, h.revisionCount(t))
		}
	})
	t.Run("unknown coin by code and by id", func(t *testing.T) {
		h := newHarness(t, true)
		for _, coin := range []string{"nope", uuid.New().String()} {
			body := fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":6,"reason":"x"}`, usdtNile, coin)
			status, decoded := h.do(t, http.MethodPost, h.admitPath(), body)
			if status != http.StatusBadRequest || !strings.Contains(errorMessage(decoded), "no ledger coin matches") {
				t.Fatalf("coin %q: status = %d, body=%v", coin, status, decoded)
			}
		}
		if got := h.revisionCount(t); got != 1 {
			t.Fatalf("%d revisions, want 1", got)
		}
	})
	t.Run("invalid bodies", func(t *testing.T) {
		h := newHarness(t, true)
		for name, body := range map[string]string{
			"null":              `null`,
			"missing decimals":  fmt.Sprintf(`{"contract":%q,"coin":%q,"reason":"x"}`, usdtNile, h.coin),
			"negative decimals": fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":-1,"reason":"x"}`, usdtNile, h.coin),
			"missing coin":      fmt.Sprintf(`{"contract":%q,"decimals":6,"reason":"x"}`, usdtNile),
			"missing contract":  fmt.Sprintf(`{"coin":%q,"decimals":6,"reason":"x"}`, h.coin),
			"blank reason":      fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":6,"reason":"  "}`, usdtNile, h.coin),
			"unknown field":     fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":6,"reason":"x","standard":"evm"}`, usdtNile, h.coin),
		} {
			status, decoded := h.do(t, http.MethodPost, h.admitPath(), body)
			if status != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400; body=%v", name, status, decoded)
			}
		}
		if h.describer.calls != 0 {
			t.Fatalf("an invalid body reached the contract %d times", h.describer.calls)
		}
	})
	t.Run("unknown network", func(t *testing.T) {
		h := newHarness(t, true)
		status, _ := h.do(t, http.MethodPost, "/api/v1/networks/"+uuid.New().String()+"/assets", h.admitBody(6))
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", status)
		}
	})
}

func (h *harness) holdLease(t *testing.T, duration time.Duration) time.Time {
	t.Helper()
	var expiry time.Time
	if err := h.db.Raw(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'scanner-tick', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + ?::interval
		 WHERE blockchain_id = ?
		RETURNING lease_expires_at`, fmt.Sprintf("%d milliseconds", duration.Milliseconds()),
		h.networkID).Scan(&expiry).Error; err != nil {
		t.Fatal(err)
	}
	return expiry
}

func (h *harness) databaseNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := h.db.Raw(`SELECT clock_timestamp()`).Scan(&now).Error; err != nil {
		t.Fatal(err)
	}
	return now
}

// The lease must still be live when the request begins, or the retry was never exercised.
func TestAdmitWaitsOutAScannerTick(t *testing.T) {
	h := newHarness(t, true)
	expiry := h.holdLease(t, 1500*time.Millisecond)
	startedAt := h.databaseNow(t)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	respondedAt := h.databaseNow(t)

	if !startedAt.Before(expiry) {
		t.Fatalf("the lease expired before the request began (%s >= %s); the retry was not exercised",
			startedAt, expiry)
	}
	if status != http.StatusAccepted {
		t.Fatalf("admit under a scanner lease: status = %d, body=%v", status, body)
	}
	if respondedAt.Before(expiry) {
		t.Fatalf("the admission landed at %s while the lease ran until %s", respondedAt, expiry)
	}
	if got := h.revisionCount(t); got != 2 {
		t.Fatalf("%d revisions, want 2", got)
	}
}

func TestAdmitGivesUpOnAScannerThatNeverYields(t *testing.T) {
	h := newHarness(t, true)
	h.holdLease(t, 30*time.Second)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusConflict || errorCode(body) != reasonScannerBusy {
		t.Fatalf("status = %d, body=%v", status, body)
	}
	if got := h.revisionCount(t); got != 1 {
		t.Fatalf("%d revisions, want 1", got)
	}
}

func TestEnableActivatesWithTheRequestedCapabilities(t *testing.T) {
	h := newHarness(t, true)
	id := h.admit(t)

	status, body := h.do(t, http.MethodPost, h.enablePath(id),
		`{"deposit":true,"withdraw":true,"verification_source":"tronscan+issuer","reason":"merchant requested USDT"}`)
	if status != http.StatusOK {
		t.Fatalf("enable status = %d, body=%v", status, body)
	}
	if body["asset_id"] != id || body["verified_position"] != float64(1) ||
		body["verified_block_hash"] != blockHash || body["audit_event_id"] == nil {
		t.Fatalf("activation = %v", body)
	}
	asset := h.asset(t, id)
	if asset.State != "active" || !asset.Deposit || !asset.Withdraw || asset.Sweep ||
		asset.VerifiedPosition == nil || *asset.VerifiedPosition != 1 ||
		asset.Source == nil || *asset.Source != "tronscan+issuer" {
		t.Fatalf("active asset = %+v", asset)
	}
	if got := h.audits(t, "chain_asset.enable", id); got != 1 {
		t.Fatalf("%d enable audit rows by operator:console, want 1", got)
	}
}

func TestEnableRefusesWithAReasonAnOperatorCanActOn(t *testing.T) {
	enableBody := `{"deposit":true,"withdraw":false,"verification_source":"tronscan","reason":"verified"}`

	t.Run("never admitted", func(t *testing.T) {
		h := newHarness(t, true)
		status, body := h.do(t, http.MethodPost, h.enablePath(uuid.New().String()), enableBody)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%v", status, body)
		}
	})
	t.Run("already active", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		if status, body := h.do(t, http.MethodPost, h.enablePath(id), enableBody); status != http.StatusOK {
			t.Fatalf("first enable status = %d, body=%v", status, body)
		}
		status, body := h.do(t, http.MethodPost, h.enablePath(id), enableBody)
		if status != http.StatusConflict || errorCode(body) != reasonAlreadyActive {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("quarantined is not pending", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		testutil.MustExec(t, h.db, `
			UPDATE chain_assets SET state = 'quarantined', reason_code = 'operator_hold'
			 WHERE id = ?`, id)
		status, body := h.do(t, http.MethodPost, h.enablePath(id), enableBody)
		if status != http.StatusConflict || errorCode(body) != reasonAssetNotPending {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if !strings.Contains(errorMessage(body), "quarantined") {
			t.Fatalf("the refusal does not name the state: %v", errorMessage(body))
		}
	})
	t.Run("halted chain cannot verify", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		testutil.MustExec(t, h.db, `
			UPDATE chain_sync_checkpoints
			   SET halted_at = clock_timestamp(), halt_reason = 'test halt'
			 WHERE blockchain_id = ?`, h.networkID)
		status, body := h.do(t, http.MethodPost, h.enablePath(id), enableBody)
		if status != http.StatusConflict || errorCode(body) != reasonCheckpointUnusable {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if !strings.Contains(errorMessage(body), "restart") {
			t.Fatalf("the refusal does not tell the operator to restart: %v", errorMessage(body))
		}
		if asset := h.asset(t, id); asset.State != "pending_validation" {
			t.Fatalf("a refused enable moved the asset to %s", asset.State)
		}
	})
	t.Run("invalid bodies", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		for name, body := range map[string]string{
			"no capability":               `{"verification_source":"tronscan","reason":"verified"}`,
			"missing verification_source": `{"deposit":true,"reason":"verified"}`,
			"blank reason":                `{"deposit":true,"verification_source":"tronscan","reason":" "}`,
			"null":                        `null`,
		} {
			status, decoded := h.do(t, http.MethodPost, h.enablePath(id), body)
			if status != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400; body=%v", name, status, decoded)
			}
		}
		status, _ := h.do(t, http.MethodPost, h.enablePath("not-a-uuid"), enableBody)
		if status != http.StatusBadRequest {
			t.Fatalf("bad asset id status = %d, want 400", status)
		}
		if asset := h.asset(t, id); asset.State != "pending_validation" {
			t.Fatalf("an invalid body moved the asset to %s", asset.State)
		}
	})
}

// The audit rule ops keeps, refused here first so it never reaches ops as a server error.
func TestTheConsoleDoorsRefuseWhatTheAuditRuleRefuses(t *testing.T) {
	for _, text := range []string{"first\u2028second", "first\u2029second", "\u2800", "\u3164", "a\u200bb", "x\u0378y"} {
		if _, err := printable(text, "reason"); err == nil || !strings.Contains(err.Error(), "printable characters") {
			t.Errorf("the console's door took %q", text)
		}
	}
	if got, err := printable("  merchant requested USDT  ", "reason"); err != nil || got != "merchant requested USDT" {
		t.Fatalf("printable = %q, %v", got, err)
	}
}

// The error envelope's code and message; empty when the body is not one.
// A token listed under a coin's code is that coin's money to a merchant: neither door takes a bare key, and a second
// active asset of one coin on one network needs a person to say so.
func TestListingTakesTheConsolesRowAndASecondAssetOfACoinIsConfirmed(t *testing.T) {
	h := newHarness(t, true)
	if status, body := h.doBare(t, http.MethodPost, h.admitPath(), h.admitBody(6)); status != http.StatusBadRequest ||
		!strings.Contains(errorMessage(body), "console_audit_event_id") {
		t.Fatalf("a bare listing = %d %v, want 400 naming the console's row", status, body)
	}
	first := h.admit(t)
	const enableBody = `{"deposit":true,"withdraw":true,"verification_source":"tronscan","reason":"verified"}`
	other := testutil.ConsoleBoundBody(t, h.db, "admin_console.assets.enable", "chain_asset", first,
		strings.Replace(enableBody, `"withdraw":true`, `"withdraw":false`, 1))
	for name, body := range map[string]string{
		"no console row":            enableBody,
		"a row of another decision": strings.Replace(other, `"withdraw":false`, `"withdraw":true`, 1),
	} {
		if status, refused := h.doBare(t, http.MethodPost, h.enablePath(first), body); status != http.StatusBadRequest {
			t.Fatalf("%s = %d %v, want 400", name, status, refused)
		}
	}
	if status, body := h.do(t, http.MethodPost, h.enablePath(first), enableBody); status != http.StatusOK {
		t.Fatalf("enable the first = %d %v", status, body)
	}

	h.describer.description.Contract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	status, admitted := h.do(t, http.MethodPost, h.admitPath(), strings.Replace(h.admitBody(6), usdtNile,
		h.describer.description.Contract, 1))
	if status != http.StatusAccepted {
		t.Fatalf("admit the second = %d %v", status, admitted)
	}
	second := admitted["asset_id"].(string)
	status, refused := h.do(t, http.MethodPost, h.enablePath(second), enableBody)
	if status != http.StatusConflict || errorCode(refused) != reasonCoinAlreadyActive ||
		!strings.Contains(errorMessage(refused), first) {
		t.Fatalf("a second active asset of the coin = %d %v, want 409 naming the first", status, refused)
	}
	if asset := h.asset(t, second); asset.State != "pending_validation" {
		t.Fatalf("a refused enable moved the asset to %s", asset.State)
	}
	confirmed := strings.Replace(enableBody, `"reason"`, `"confirm_same_coin":true,"reason"`, 1)
	if status, body := h.do(t, http.MethodPost, h.enablePath(second), confirmed); status != http.StatusOK {
		t.Fatalf("the confirmed second = %d %v", status, body)
	}
	var beside bool
	if err := h.db.Raw(`SELECT (after_state->>'beside_active_asset')::boolean FROM audit_events
		WHERE action = 'chain_asset.enable' AND target_id = ?`, second).Scan(&beside).Error; err != nil || !beside {
		t.Fatalf("the enable's audit row says beside an active asset = %v (%v)", beside, err)
	}
}

func errorCode(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	code, _ := detail["code"].(string)
	return code
}

func errorMessage(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	message, _ := detail["message"].(string)
	return message
}
