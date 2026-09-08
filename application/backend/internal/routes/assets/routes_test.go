package assets

// The console's token listing flow against a real database and a fake
// describer. The property under test is that the route adds no second way to
// list a token: what it admits is ops.AdmitAsset's own revision with the
// decimals the chain reported, and what it enables is ops.EnableAsset's own
// activation at the chain's own position.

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

	"fiatless/internal/apiauth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/testutil"
	"fiatless/internal/tokenmeta"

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

// usdtNile is USDT on Nile, in its canonical base58check spelling.
const usdtNile = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"

const blockHash = "0x" + "abababababababababababababababababababababababababababababababab"

// networkFamily is what seeding one chain's network needs: its catalog rows,
// CAIP-2 identity and the stream its live scanner owns.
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

func tronNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	return canonicalNetwork(t, db, tronFamily)
}

// canonicalNetwork seeds a provisioned network whose scanner has ingested
// one block and is running, through the real provisioning path so revision
// 1 is live and the checkpoint's foreign key holds.
func canonicalNetwork(t *testing.T, db *gorm.DB, family networkFamily) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	coinCode = strings.ToLower(family.symbol) + "-" + suffix
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, ?, ?, true)`, coinID, coinCode, family.chain+" native", family.symbol)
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
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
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

// newHarness mounts the routes over a seeded network. The describer map is
// the shape server/router.go builds from chains.CollectTokenDescribers.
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
	handler := NewHandler(db, describers)
	handler.Register(router)
	return &harness{db: db, networkID: networkID, coin: coin, describer: describer, handler: handler, router: router}
}

// shortAdoptionWait makes the post-admission wait fit a test, restoring the
// production budget afterwards.
func shortAdoptionWait(t *testing.T, budget time.Duration) {
	t.Helper()
	previousBudget, previousStep := adoptionBudget, adoptionStep
	adoptionBudget, adoptionStep = budget, 10*time.Millisecond
	t.Cleanup(func() { adoptionBudget, adoptionStep = previousBudget, previousStep })
}

// newRequest authenticates as the console's service key, the way authorizeAPI
// would have: the routes are mounted bare here, so the principal is attached
// by hand.
func (h *harness) newRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	digest := sha256.Sum256([]byte("console-assets-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(
		`[{"id":"console","project_id":%q,"sha256":%q,"scopes":["admin:chains"]}]`,
		uuid.New(), hex.EncodeToString(digest[:])))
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

func (h *harness) do(t *testing.T, method, path, body string) (int, map[string]any) {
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
	return "/api/v1/blockchains/" + h.networkID.String() + "/tokens/describe?contract=" + contract
}

func (h *harness) admitPath() string {
	return "/api/v1/blockchains/" + h.networkID.String() + "/assets"
}

func (h *harness) enablePath(chainAssetID string) string {
	return h.admitPath() + "/" + chainAssetID + "/enable"
}

func (h *harness) admitBody(decimals int) string {
	return fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":%d,"reason":"merchant requested USDT"}`,
		usdtNile, h.coin, decimals)
}

// admit runs the happy admission and returns the chain asset id.
func (h *harness) admit(t *testing.T) string {
	t.Helper()
	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted {
		t.Fatalf("admit status = %d, body=%v", status, body)
	}
	return body["chain_asset_id"].(string)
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
	if err := h.db.Raw(`SELECT count(*) FROM chain_asset_states WHERE blockchain_id = ?`,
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
		SELECT state, deposit_enabled, withdraw_enabled, sweep_enabled, verified_position,
		       verification->>'source' AS source
		  FROM chain_asset_states WHERE chain_asset_id = ?`, chainAssetID).Scan(&found)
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
		 WHERE action = ? AND target_id = ? AND actor_id = 'operator:console'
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
	if body["blockchain_id"] != h.networkID.String() || body["standard"] != "tron_trc20" ||
		body["contract"] != usdtNile || body["name"] != "Tether USD" || body["symbol"] != "USDT" ||
		body["decimals"] != float64(6) || body["chain_asset_id"] != expectedAssetID(h.networkID) ||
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
		body["state"] != "pending_validation" || body["chain_asset_id"] != id {
		t.Fatalf("description after admission = %d %v", status, body)
	}
}

func TestDescribeRefusesWithAReasonAnOperatorCanActOn(t *testing.T) {
	t.Run("no describer writes nothing", func(t *testing.T) {
		h := newHarness(t, false)
		status, body := h.do(t, http.MethodGet, h.describePath(usdtNile), "")
		if status != http.StatusConflict || body["reason"] != reasonNoDescriber {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if message, _ := body["message"].(string); message == "" {
			t.Fatalf("a refusal without a sentence the operator can act on: %v", body)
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
		if status != http.StatusConflict || body["reason"] != reasonNotAToken {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("invalid contract", func(t *testing.T) {
		h := newHarness(t, true)
		h.describer.err = fmt.Errorf("%w: checksum", tokenmeta.ErrInvalidContract)
		status, body := h.do(t, http.MethodGet, h.describePath("nonsense"), "")
		if status != http.StatusBadRequest || !strings.Contains(body["error"].(string), "invalid contract") {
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
	t.Run("unknown network, bad id, missing contract", func(t *testing.T) {
		h := newHarness(t, true)
		status, _ := h.do(t, http.MethodGet,
			"/api/v1/blockchains/"+uuid.New().String()+"/tokens/describe?contract="+usdtNile, "")
		if status != http.StatusNotFound {
			t.Fatalf("unknown network status = %d, want 404", status)
		}
		status, _ = h.do(t, http.MethodGet, "/api/v1/blockchains/not-a-uuid/tokens/describe?contract="+usdtNile, "")
		if status != http.StatusBadRequest {
			t.Fatalf("bad id status = %d, want 400", status)
		}
		status, _ = h.do(t, http.MethodGet, h.describePath(""), "")
		if status != http.StatusBadRequest {
			t.Fatalf("missing contract status = %d, want 400", status)
		}
	})
}

// TestAdmitPublishesAnInertAssetThatNeedsARestart: a network whose scanner
// reports no live revision (a runtime that cannot adopt in-process) still
// gets the honest answer, a restart.
func TestAdmitPublishesAnInertAssetThatNeedsARestart(t *testing.T) {
	h := newHarness(t, true)
	shortAdoptionWait(t, 100*time.Millisecond)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted {
		t.Fatalf("admit status = %d, body=%v", status, body)
	}
	id := expectedAssetID(h.networkID)
	if body["chain_asset_id"] != id || body["revision"] != float64(2) || body["asset_count"] != float64(2) ||
		body["already_admitted"] != false || body["status"] != "pending_restart" {
		t.Fatalf("admission = %v", body)
	}
	// The operator reads the token and the network, never a revision number.
	if message := body["message"].(string); !strings.Contains(message, "USDT is admitted on Tron") ||
		!strings.Contains(message, "Restart the backend") || strings.Contains(message, "evision") {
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

	// Pressing the button twice publishes nothing more and needs no restart.
	status, body = h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusOK || body["status"] != "admitted" || body["already_admitted"] != true ||
		body["chain_asset_id"] != id || body["revision"] != float64(2) {
		t.Fatalf("second admit = %d %v", status, body)
	}
	if message := body["message"].(string); !strings.Contains(message, "USDT was already admitted on Tron") ||
		strings.Contains(message, "evision") {
		t.Fatalf("repeat message = %q", message)
	}
	if got := h.revisionCount(t); got != 2 {
		t.Fatalf("%d revisions after a repeat admit, want 2", got)
	}
}

// TestAdmitAnswersAdoptedOnceTheScannerCatchesUp: the scanner reports its
// live revision; the route waits for it to reach the one just published and
// tells the operator the token is already decoded, no restart.
func TestAdmitAnswersAdoptedOnceTheScannerCatchesUp(t *testing.T) {
	h := newHarness(t, true)
	shortAdoptionWait(t, 2*time.Second)
	var polls int
	h.handler.SetLiveRevisions(map[uuid.UUID]func() int64{
		h.networkID: func() int64 {
			// The scanner is still on revision 1 for the first few polls, the
			// way a real one is until its next tick claims and reloads.
			polls++
			if polls < 4 {
				return 1
			}
			return 2
		},
	})

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted || body["status"] != "adopted" || body["revision"] != float64(2) {
		t.Fatalf("admit = %d %v", status, body)
	}
	if message := body["message"].(string); !strings.Contains(message, "USDT is admitted on Tron") ||
		!strings.Contains(message, "already decodes it") || strings.Contains(message, "estart") {
		t.Fatalf("message = %q", message)
	}
	if polls < 4 {
		t.Fatalf("the route answered after %d polls, before the scanner had caught up", polls)
	}
}

// TestAdmitStillSaysRestartWhenTheScannerNeverCatchesUp: a live reporter
// that stays behind for the whole budget means the process did not adopt
// the revision, and the honest answer is the restart.
func TestAdmitStillSaysRestartWhenTheScannerNeverCatchesUp(t *testing.T) {
	h := newHarness(t, true)
	budget := 300 * time.Millisecond
	shortAdoptionWait(t, budget)
	h.handler.SetLiveRevisions(map[uuid.UUID]func() int64{
		h.networkID: func() int64 { return 1 },
	})

	started := time.Now()
	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusAccepted || body["status"] != "pending_restart" {
		t.Fatalf("admit = %d %v", status, body)
	}
	if waited := time.Since(started); waited < budget {
		t.Fatalf("the route gave up after %s, before the %s budget; it did not wait for the scanner", waited, budget)
	}
	if message := body["message"].(string); !strings.Contains(message, "Restart the backend") {
		t.Fatalf("message = %q", message)
	}
}

// TestAdmitRefusesMismatchedDecimals: the chain says 6, the request says 18;
// nothing is published, not even with the chain's own value.
func TestAdmitRefusesMismatchedDecimals(t *testing.T) {
	h := newHarness(t, true)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(18))
	if status != http.StatusConflict || body["reason"] != reasonDecimalsMismatch {
		t.Fatalf("status = %d, body=%v", status, body)
	}
	message, _ := body["message"].(string)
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
		if status != http.StatusConflict || body["reason"] != reasonNoDescriber {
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
		if status != http.StatusConflict || body["reason"] != reasonNotAToken {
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
		if status != http.StatusConflict || body["reason"] != reasonCheckpointHalted {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if got := h.revisionCount(t); got != 1 {
			t.Fatalf("%d revisions, want 1", got)
		}
	})
	t.Run("unknown coin by code and by id", func(t *testing.T) {
		h := newHarness(t, true)
		for _, coin := range []string{"nope", uuid.New().String()} {
			body := fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":6,"reason":"x"}`, usdtNile, coin)
			status, decoded := h.do(t, http.MethodPost, h.admitPath(), body)
			if status != http.StatusBadRequest || !strings.Contains(decoded["error"].(string), "no ledger coin matches") {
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
		status, _ := h.do(t, http.MethodPost, "/api/v1/blockchains/"+uuid.New().String()+"/assets", h.admitBody(6))
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", status)
		}
	})
}

// holdLease makes a scanner tick hold the checkpoint lease for the duration,
// the way adoption sees one, and returns the expiry by the database clock.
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

// TestAdmitWaitsOutAScannerTick: adoption refuses while the lease is held;
// the route waits and the admission lands once the tick ends. Both clocks
// are the database's, and the test insists the lease was still live when the
// request began, or the retry was never exercised.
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
	previous := scannerBusyBudget
	scannerBusyBudget = 600 * time.Millisecond
	t.Cleanup(func() { scannerBusyBudget = previous })

	h := newHarness(t, true)
	h.holdLease(t, 30*time.Second)

	status, body := h.do(t, http.MethodPost, h.admitPath(), h.admitBody(6))
	if status != http.StatusConflict || body["reason"] != reasonScannerBusy {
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
		`{"deposit":true,"withdraw":true,"sweep":false,"verified_by":"tronscan+issuer","reason":"merchant requested USDT"}`)
	if status != http.StatusOK {
		t.Fatalf("enable status = %d, body=%v", status, body)
	}
	if body["chain_asset_id"] != id || body["verified_position"] != float64(1) ||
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
	enableBody := `{"deposit":true,"verified_by":"tronscan","reason":"verified"}`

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
		if status != http.StatusConflict || body["reason"] != reasonAlreadyActive {
			t.Fatalf("status = %d, body=%v", status, body)
		}
	})
	t.Run("quarantined is not pending", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		testutil.MustExec(t, h.db, `
			UPDATE chain_asset_states SET state = 'quarantined', reason_code = 'operator_hold'
			 WHERE chain_asset_id = ?`, id)
		status, body := h.do(t, http.MethodPost, h.enablePath(id), enableBody)
		if status != http.StatusConflict || body["reason"] != reasonAssetNotPending {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if !strings.Contains(body["message"].(string), "quarantined") {
			t.Fatalf("the refusal does not name the state: %v", body["message"])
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
		if status != http.StatusConflict || body["reason"] != reasonCheckpointUnusable {
			t.Fatalf("status = %d, body=%v", status, body)
		}
		if !strings.Contains(body["message"].(string), "restart") {
			t.Fatalf("the refusal does not tell the operator to restart: %v", body["message"])
		}
		if asset := h.asset(t, id); asset.State != "pending_validation" {
			t.Fatalf("a refused enable moved the asset to %s", asset.State)
		}
	})
	t.Run("invalid bodies", func(t *testing.T) {
		h := newHarness(t, true)
		id := h.admit(t)
		for name, body := range map[string]string{
			"no capability":       `{"verified_by":"tronscan","reason":"verified"}`,
			"missing verified_by": `{"deposit":true,"reason":"verified"}`,
			"blank reason":        `{"deposit":true,"verified_by":"tronscan","reason":" "}`,
			"null":                `null`,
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
