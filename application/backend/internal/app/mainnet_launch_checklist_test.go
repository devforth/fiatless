package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tyler-smith/go-bip39"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/server"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
	"github.com/devforth/fiatless/application/backend/internal/wallets/tron"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

const checklistAPIKey = "launch-checklist-api-key"

// The checklist as an operator follows it on a fresh, migrated database: its settings, statements and command
// lines as written. Ethereum and BSC come up with deposits, payouts and sweeping beside Tron, and the tokens list.
func TestTheMainnetLaunchChecklistBringsTheLaunchNetworksUp(t *testing.T) {
	doc := readLaunchChecklist(t)
	admin := testutil.NewPostgresDB(t)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	tronID := constants.GetTronBlockchainID(models.TronMainnet)
	launch := []uuid.UUID{tronID, ethereum, bsc}

	// What the mainnet contracts answered on 2026-10-13, so a wrong number in the table fails here.
	decimals := map[string]map[string]int{
		"Ethereum": {"0xdac17f958d2ee523a2206206994597c13d831ec7": 6, "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48": 6},
		"BSC":      {"0x55d398326f99059ff775485246999027b3197955": 18, "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d": 18},
	}
	listing := doc.table(t, "5.")
	if len(listing) != 5 {
		t.Fatalf("section 5 lists %d tokens (%v), want the launch networks' five", len(listing), listing)
	}

	// Section 2: one fresh seed per network; the rest is what production.env.reference and the operator supply.
	seeds := map[uuid.UUID]string{tronID: freshSeed(t), ethereum: freshSeed(t), bsc: freshSeed(t)}
	digest := sha256.Sum256([]byte(checklistAPIKey))
	tronNode := app.MainnetTronNode(t)
	for name, value := range map[string]string{
		"MODE":         string(config.ModeMainnet),
		"DATABASE_DSN": testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole),
		"API_AUTH_KEYS_JSON": fmt.Sprintf(`[{"id":"launch-checklist","sha256":%q,"scopes":["ledger:read","admin:metrics"]}]`,
			hex.EncodeToString(digest[:])),
		"WEBHOOK_SIGNING_KEY":        strings.Repeat("A", 43),
		"TRON_WALLET_MNEMONIC":       seeds[tronID],
		"ETHEREUM_WALLET_MNEMONIC":   seeds[ethereum],
		"BSC_WALLET_MNEMONIC":        seeds[bsc],
		"ETHEREUM_NODE_URL":          app.LaunchEVMNode(t, 1, decimals["Ethereum"]),
		"BSC_NODE_URL":               app.LaunchEVMNode(t, 56, decimals["BSC"]),
		"TRON_NODE_ADDRESS":          tronNode,
		"TRON_SOLIDITY_NODE_ADDRESS": tronNode,
		"TRONSCAN_BASE_URL":          "http://127.0.0.1:1",
	} {
		t.Setenv(name, value)
	}
	// Section 3, line by line, and the default depth its table gives each network.
	for _, line := range doc.block(t, "3.", "sh") {
		name, value, _ := strings.Cut(line, "=")
		t.Setenv(name, value)
	}
	depths := map[uuid.UUID]int64{}
	for _, row := range doc.table(t, "3.") {
		network, named := map[string]uuid.UUID{"Tron": tronID, "Ethereum": ethereum, "BSC": bsc}[row[0]]
		depth, err := strconv.ParseInt(row[1], 10, 64)
		if !named || err != nil {
			t.Fatalf("section 3's table row %v names no launch network and depth", row)
		}
		depths[network] = depth
	}
	if len(depths) != 3 {
		t.Fatalf("section 3 gives the depths %v, want one for each launch network", depths)
	}

	// Section 4.1: the first start writes the catalog, binds each treasury from its seed, seeds each network at its
	// default depth and composes its three lanes.
	requireLaunchLanes(t, startMainnet(t), launch)

	// Section 4.2: the treasury each network's page shows is the one the operator's tools derived.
	for network, address := range treasuries(t, seeds) {
		var bound string
		if err := admin.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`, network).
			Scan(&bound).Error; err != nil || bound != address {
			t.Fatalf("network %s is bound to %q (%v), want the treasury its seed derives, %s", network, bound, err,
				address)
		}
	}
	for _, network := range launch {
		var depth int64
		if err := admin.Raw(`
			SELECT policy.required_confirmation_count
			  FROM confirmation_policy_heads AS head
			  JOIN confirmation_policies AS policy ON policy.id = head.policy_id AND policy.version = head.policy_version
			 WHERE head.blockchain_id = ?`, network).Scan(&depth).Error; err != nil || depth != depths[network] {
			t.Fatalf("network %s confirms at %d (%v), want section 3's %d", network, depth, err, depths[network])
		}
	}

	// Section 5: each row through the console's Add token and Enable, as the api's role runs them. Tron's reader
	// stands in for a TRC-20 call the fake node lacks.
	ctx := context.Background()
	console := runtimeConnection(t, admin)
	describer := func(network uuid.UUID) tokenmeta.Describer {
		if network == tronID {
			return testutil.TokenContract{Decimals: 6}
		}
		reader, release, err := chains.TokenReaders(config.ModeMainnet)(ctx, network)
		if err != nil {
			t.Fatalf("read network %s's contracts: %v", network, err)
		}
		t.Cleanup(release)
		return reader
	}
	var tokens []uuid.UUID
	for _, row := range listing {
		network, named := map[string]uuid.UUID{"Tron": tronID, "Ethereum": ethereum, "BSC": bsc}[row[0]]
		if !named {
			t.Fatalf("section 5 names network %q", row[0])
		}
		decimals, err := strconv.Atoi(row[4])
		if err != nil {
			t.Fatalf("section 5 gives %s %s decimals %q: %v", row[0], row[1], row[4], err)
		}
		admitted, err := ops.AdmitAsset(ctx, console, ops.AdmitAssetRequest{
			BlockchainID: network, Standard: models.AssetStandard(row[2]), Contract: row[3], Decimals: decimals,
			Describer: describer(network), Coin: row[5], Operator: "operator:console", Reason: "launch token",
		})
		if err != nil {
			t.Fatalf("add %s %s: %v", row[0], row[1], err)
		}
		if _, err := ops.EnableAsset(ctx, console, ops.EnableAssetRequest{
			BlockchainID: network, ChainAssetID: admitted.ChainAssetID, Deposit: true, Withdraw: true,
			Operator: "operator:console", Reason: "launch token", VerificationSource: "issuer page",
		}); err != nil {
			t.Fatalf("enable %s %s: %v", row[0], row[1], err)
		}
		tokens = append(tokens, admitted.ChainAssetID)
	}

	// Section 6: each native coin first, then each token, on the network's page; then the restart.
	var swept []uuid.UUID
	for _, network := range launch {
		swept = append(swept, chainprovisioning.DeriveCanonicalAssetID(network, "native"))
	}
	for _, asset := range append(swept, tokens...) {
		if _, err := ops.SetSweepPolicy(ctx, console, ops.SetSweepPolicyRequest{ChainAssetID: asset,
			MinimumSweepAmount: "1", RetainAmount: "0", Operator: "operator:console", Reason: "launch sweep"},
			sweeps.ValidateEnteredPolicy); err != nil {
			t.Fatalf("set the sweep policy of %s: %v", asset, err)
		}
	}
	started := startMainnet(t)
	requireLaunchLanes(t, started, launch)
	requireSweptTokens(t, admin, started, launch)

	// Section 7, as the operator reads it.
	requireChecklistAcceptance(t, started, depths, len(tokens))
}

type launchChecklist string

func readLaunchChecklist(t *testing.T) launchChecklist {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate", "install",
		"launch-checklist.md"))
	if err != nil {
		t.Fatalf("read the launch checklist: %v", err)
	}
	return launchChecklist(raw)
}

// From "## <number>" to the next section.
func (doc launchChecklist) section(t *testing.T, number string) string {
	t.Helper()
	_, rest, found := strings.Cut(string(doc), "\n## "+number+" ")
	if !found {
		t.Fatalf("the checklist has no section %s", number)
	}
	body, _, _ := strings.Cut(rest, "\n## ")
	return body
}

// The lines of the section's first fenced block of this language.
func (doc launchChecklist) block(t *testing.T, number, language string) []string {
	t.Helper()
	var lines []string
	inside := false
	for _, line := range strings.Split(doc.section(t, number), "\n") {
		switch trimmed := strings.TrimSpace(line); {
		case !inside && trimmed == "```"+language:
			inside = true
		case inside && trimmed == "```":
			return lines
		case inside && trimmed != "":
			lines = append(lines, trimmed)
		}
	}
	t.Fatalf("section %s has no %s block", number, language)
	return nil
}

// Each data row of the section's tables, cells unquoted; the header and its rule are skipped.
func (doc launchChecklist) table(t *testing.T, number string) [][]string {
	t.Helper()
	var rows [][]string
	for _, line := range strings.Split(doc.section(t, number), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "| ---") || strings.HasPrefix(line, "| Network") {
			continue
		}
		var cells []string
		for _, cell := range strings.Split(strings.Trim(line, "|"), "|") {
			cells = append(cells, strings.Trim(strings.TrimSpace(cell), "`"))
		}
		rows = append(rows, cells)
	}
	return rows
}

func startMainnet(t *testing.T) *app.App {
	t.Helper()
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the mainnet configuration: %v", err)
	}
	application, err := app.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("app.New on mainnet: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	return application
}

// Deposits, payouts and sweeping on each network, as the merchant API publishes them.
func requireLaunchLanes(t *testing.T, application *app.App, networks []uuid.UUID) {
	t.Helper()
	if len(application.ChainFailures) != 0 {
		t.Fatalf("mainnet left out %v", application.ChainFailures)
	}
	capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		if !slices.ContainsFunc(capabilities, func(capability repositories.RuntimeAssetCapability) bool {
			return capability.NetworkID == network && capability.Standard == models.AssetStandardNative &&
				capability.DepositEnabled && capability.WithdrawalEnabled && capability.SweepEnabled
		}) {
			t.Fatalf("network %s does not publish deposits, payouts and sweeping: %+v", network, capabilities)
		}
	}
}

// Each network's sweep lane carries every policy section 6 set: its native coin's and its tokens'.
func requireSweptTokens(t *testing.T, admin *gorm.DB, application *app.App, networks []uuid.UUID) {
	t.Helper()
	capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		var keys []string
		if err := admin.Raw(`SELECT asset_key FROM chain_assets WHERE blockchain_id = ? ORDER BY asset_key`,
			network).Scan(&keys).Error; err != nil {
			t.Fatal(err)
		}
		for _, capability := range capabilities {
			if capability.NetworkID != network || capability.Standard != models.AssetStandardNative {
				continue
			}
			for _, key := range keys {
				if !slices.Contains(capability.SweepAssetKeys(), key) {
					t.Fatalf("network %s sweeps %v, not %s", network, capability.SweepAssetKeys(), key)
				}
			}
		}
	}
}

func requireChecklistAcceptance(t *testing.T, application *app.App, depths map[uuid.UUID]int64, tokens int) {
	t.Helper()
	router := server.NewRouter(application)
	get := func(path string, into any) {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+checklistAPIKey)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if err := json.Unmarshal(response.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s = %d %s: %v", path, response.Code, response.Body.String(), err)
		}
	}
	var readiness struct {
		Status string
		Checks []struct{ Name, Status, Detail string }
	}
	get("/readyz", &readiness)
	checks := map[string]string{}
	for _, check := range readiness.Checks {
		checks[check.Name] = check.Detail
	}
	if readiness.Status != "ready" || checks["chains"] != "" ||
		!strings.HasPrefix(checks["money_lanes"], "enabled: EVM (Ethereum/BSC), Tron") {
		t.Fatalf("readiness after the checklist: %+v", readiness)
	}
	var networks struct {
		Data []struct {
			ID            uuid.UUID
			Testnet       bool
			Confirmations struct{ Required int64 }
		}
	}
	get("/api/v1/networks", &networks)
	listed := map[uuid.UUID]int64{}
	for _, network := range networks.Data {
		if !network.Testnet {
			listed[network.ID] = network.Confirmations.Required
		}
	}
	if len(listed) != len(depths) {
		t.Fatalf("GET /api/v1/networks lists %v, want %v", listed, depths)
	}
	for network, depth := range depths {
		if listed[network] != depth {
			t.Fatalf("GET /api/v1/networks lists %v, want %v", listed, depths)
		}
	}
	var assets struct {
		Data []struct {
			Standard     string
			Capabilities struct{ Deposit, Payout bool }
		}
	}
	get("/api/v1/assets", &assets)
	open := 0
	for _, asset := range assets.Data {
		if asset.Standard != string(models.AssetStandardNative) && asset.Capabilities.Deposit && asset.Capabilities.Payout {
			open++
		}
	}
	if open != tokens {
		t.Fatalf("GET /api/v1/assets opens %d tokens, want %d: %+v", open, tokens, assets.Data)
	}
}

func freshSeed(t *testing.T) string {
	t.Helper()
	entropy, err := bip39.NewEntropy(128)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := bip39.NewMnemonic(entropy)
	if err != nil {
		t.Fatal(err)
	}
	return seed
}

// What two offline tools derive from each seed: index 0, EIP-55 on EVM.
func treasuries(t *testing.T, seeds map[uuid.UUID]string) map[uuid.UUID]string {
	t.Helper()
	out := map[uuid.UUID]string{}
	for network, seed := range seeds {
		generator := wallet.NewBIP44KeyGenerator(seed, "")
		if network == constants.GetTronBlockchainID(models.TronMainnet) {
			main, err := tron.NewWalletManager(generator, nil, models.TronMainnet).GetMainWallet()
			if err != nil {
				t.Fatal(err)
			}
			out[network] = main.GetAddress().String()
			continue
		}
		main, err := evm_wallet.NewWalletManager(generator, nil, network, utils.EthereumCoinType).GetMainWallet()
		if err != nil {
			t.Fatal(err)
		}
		out[network] = main.GetAddress().String()
	}
	return out
}

// The CLI runs in the api container, as the runtime role.
func runtimeConnection(t *testing.T, admin *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, admin, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}
