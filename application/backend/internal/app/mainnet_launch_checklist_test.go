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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tyler-smith/go-bip39"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/server"
	"fiatless/internal/testutil"
	"fiatless/internal/tokenmeta"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/wallets/tron"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

const checklistAPIKey = "launch-checklist-api-key"

// The checklist as an operator follows it on a fresh, migrated database: its settings, statements and command
// lines as written. Ethereum and BSC come up with deposits, payouts and sweeping beside Tron, and the tokens list.
func TestTheMainnetLaunchChecklistBringsThePilotUp(t *testing.T) {
	doc := readLaunchChecklist(t)
	admin := testutil.NewPostgresDB(t)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	tronID := constants.GetTronBlockchainID(models.TronMainnet)
	pilot := []uuid.UUID{tronID, ethereum, bsc}

	// What the mainnet contracts answered on 2026-10-13, so a wrong number in the table fails here.
	decimals := map[string]map[string]int{
		"Ethereum": {"0xdac17f958d2ee523a2206206994597c13d831ec7": 6, "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48": 6},
		"BSC":      {"0x55d398326f99059ff775485246999027b3197955": 18, "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d": 18},
	}
	listing := doc.table(t, "5.")
	if len(listing) != 5 {
		t.Fatalf("section 5 lists %d tokens (%v), want the pilot's five", len(listing), listing)
	}

	// Section 2: one fresh seed per network; the rest is what production.env.reference and the operator supply.
	seeds := map[uuid.UUID]string{tronID: freshSeed(t), ethereum: freshSeed(t), bsc: freshSeed(t)}
	digest := sha256.Sum256([]byte(checklistAPIKey))
	tronNode := app.MainnetTronNode(t)
	for name, value := range map[string]string{
		"MODE":         string(config.ModeMainnet),
		"DATABASE_DSN": testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole),
		"API_AUTH_KEYS_JSON": fmt.Sprintf(`[{"id":"launch-checklist","sha256":%q,"scopes":["ledger:read"]}]`,
			hex.EncodeToString(digest[:])),
		"WEBHOOK_SIGNING_KEY":             strings.Repeat("A", 43),
		"TRON_WALLET_MNEMONIC":            seeds[tronID],
		"ETHEREUM_WALLET_MNEMONIC":        seeds[ethereum],
		"BSC_WALLET_MNEMONIC":             seeds[bsc],
		"ETHEREUM_NODE_URL":               app.PilotEVMNode(t, 1, decimals["Ethereum"]),
		"BSC_NODE_URL":                    app.PilotEVMNode(t, 56, decimals["BSC"]),
		"TRON_NODE_ADDRESS":               tronNode,
		"TRON_SOLIDITY_NODE_ADDRESS":      tronNode,
		"TRONSCAN_BASE_URL":               "http://127.0.0.1:1",
		"EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
		"EVM_OUTBOUND_POLICIES_JSON":      "[" + pilotPayoutPolicy(1) + "," + pilotPayoutPolicy(56) + "]",
	} {
		t.Setenv(name, value)
	}
	// Section 3, line by line.
	approved := map[uuid.UUID]int64{}
	for _, line := range doc.block(t, "3.", "sh") {
		name, value, _ := strings.Cut(line, "=")
		t.Setenv(name, value)
		network, ok := map[string]uuid.UUID{
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED":     tronID,
			"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": ethereum,
			"BSC_CANONICAL_CONFIRMATIONS_APPROVED":      bsc,
		}[name]
		if ok {
			approved[network], _ = strconv.ParseInt(value, 10, 64)
		}
	}
	if len(approved) != 3 {
		t.Fatalf("section 3 approves %v, want a depth for each pilot network", approved)
	}

	// Section 4.1: the first start writes the catalog and leaves each network out until its treasury is bound.
	first := startMainnet(t)
	for _, network := range pilot {
		if !leftOutFor(first, network, "explicitly provisioned") {
			t.Fatalf("the first start did not leave %s out for its binding: %v", network, first.ChainFailures)
		}
	}

	// Section 4.2: the checklist's own command, once per network, deriving from the api's environment.
	cli := runtimeConnection(t, admin)
	derive := ops.Treasuries
	ops.Treasuries = chains.Treasuries(config.ModeMainnet)
	t.Cleanup(func() { ops.Treasuries = derive })
	for network, address := range treasuries(t, seeds) {
		runChecklistCommand(t, cli, nil, doc.command(t, "4.", "bind-treasury", map[string]string{
			"<blockchain_id>": network.String(), "<treasury_address>": address,
			"<you>": "launch-checklist-test", "<why>": "mainnet pilot treasury",
		}))
	}

	// Section 4.3: the restart seeds each network at its approval and composes its three lanes.
	requirePilotLanes(t, startMainnet(t), pilot)
	for _, network := range pilot {
		var depth int64
		if err := admin.Raw(`
			SELECT policy.required_confirmation_count
			  FROM confirmation_policy_heads AS head
			  JOIN confirmation_policies AS policy ON policy.id = head.policy_id AND policy.version = head.policy_version
			 WHERE head.blockchain_id = ?`, network).Scan(&depth).Error; err != nil || depth != approved[network] {
			t.Fatalf("network %s confirms at %d (%v), want the approved %d", network, depth, err, approved[network])
		}
	}

	// Section 5: each line runs as the api does. Tron's reader stands in for a TRC-20 call the fake node lacks.
	rules := ops.SweepPolicyRules
	ops.SweepPolicyRules = evmsweep.ValidateEnteredPolicy
	t.Cleanup(func() { ops.SweepPolicyRules = rules })
	readers := func(ctx context.Context, network uuid.UUID) (tokenmeta.Describer, func(), error) {
		if network == tronID {
			return testutil.TokenContract{Decimals: 6}.Readers(ctx, network)
		}
		return chains.TokenReaders(config.ModeMainnet)(ctx, network)
	}
	admitted := regexp.MustCompile(`admitted asset ([0-9a-f-]{36})`)
	var tokens []string
	for _, row := range listing {
		out := runChecklistCommand(t, cli, readers, doc.command(t, "5.", "admit-asset", map[string]string{
			"<blockchain_id>": row[1], "<standard>": row[3], "<contract>": row[4], "<decimals>": row[5],
			"<coin>": row[6], "<you>": "launch-checklist-test", "<why>": "pilot token",
		}))
		match := admitted.FindStringSubmatch(out)
		if match == nil {
			t.Fatalf("admit-asset for %s %s printed no chain asset id:\n%s", row[0], row[2], out)
		}
		runChecklistCommand(t, cli, readers, doc.command(t, "5.", "enable-asset", map[string]string{
			"<blockchain_id>": row[1], "<chain_asset_id>": match[1], "<how you verified it>": "issuer page",
			"<you>": "launch-checklist-test", "<why>": "pilot token",
		}))
		tokens = append(tokens, match[1])
	}

	// Section 6: each native coin first, then each token, then the restart.
	var swept []string
	for _, row := range doc.table(t, "6.") {
		network := map[string]uuid.UUID{"Tron": tronID, "Ethereum": ethereum, "BSC": bsc}[row[0]]
		if want := chainprovisioning.DeriveCanonicalAssetID(network, "native").String(); row[2] != want {
			t.Fatalf("section 6 names %s's native coin %s; startup seeds it as %s", row[0], row[2], want)
		}
		swept = append(swept, row[2])
	}
	for _, asset := range append(swept, tokens...) {
		runChecklistCommand(t, cli, readers, doc.command(t, "6.", "set-sweep-policy", map[string]string{
			"<chain_asset_id>": asset, "<minimum>": "1", "<you>": "launch-checklist-test",
			"<why this asset is swept>": "pilot sweep",
		}))
	}
	started := startMainnet(t)
	requirePilotLanes(t, started, pilot)
	requireSweptTokens(t, admin, started, pilot)

	// Section 7, as the operator reads it.
	requireChecklistAcceptance(t, started, approved, len(tokens))
}

type launchChecklist string

func readLaunchChecklist(t *testing.T) launchChecklist {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "runbooks", "mainnet-launch-checklist.md"))
	if err != nil {
		t.Fatalf("read the mainnet launch checklist: %v", err)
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

// The section's fiatless command line for this subcommand, its placeholders filled, split as a shell would.
func (doc launchChecklist) command(t *testing.T, number, subcommand string, values map[string]string) []string {
	t.Helper()
	text := strings.ReplaceAll(doc.section(t, number), "\\\n", " ")
	_, line, found := strings.Cut(text, "/app/fiatless "+subcommand+" ")
	if !found {
		t.Fatalf("section %s has no %s command", number, subcommand)
	}
	line, _, _ = strings.Cut(line, "\n")
	for placeholder, value := range values {
		line = strings.ReplaceAll(line, placeholder, value)
	}
	if strings.Contains(line, "<") {
		t.Fatalf("section %s's %s line keeps a placeholder: %s", number, subcommand, line)
	}
	args := []string{subcommand}
	for _, field := range regexp.MustCompile(`"[^"]*"|\S+`).FindAllString(line, -1) {
		args = append(args, strings.Trim(field, `"`))
	}
	return args
}

func runChecklistCommand(t *testing.T, db *gorm.DB, readers ops.TokenReaders, args []string) string {
	t.Helper()
	var out strings.Builder
	if err := ops.Run(context.Background(), db, readers, &out, args); err != nil {
		t.Fatalf("fiatless %s: %v\n%s", strings.Join(args, " "), err, out.String())
	}
	return out.String()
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

func leftOutFor(application *app.App, network uuid.UUID, reason string) bool {
	for _, failure := range application.ChainFailures {
		if slices.Contains(failure.Networks, network) && strings.Contains(failure.Err.Error(), reason) {
			return true
		}
	}
	return false
}

// Deposits, payouts and sweeping on each network, as the merchant API publishes them.
func requirePilotLanes(t *testing.T, application *app.App, networks []uuid.UUID) {
	t.Helper()
	if len(application.ChainFailures) != 0 {
		t.Fatalf("mainnet left out %v", application.ChainFailures)
	}
	capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains, true)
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
	capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains, true)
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

func requireChecklistAcceptance(t *testing.T, application *app.App, approved map[uuid.UUID]int64, tokens int) {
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
			ID                 uuid.UUID
			Network            string
			ConfirmationPolicy struct {
				RequiredConfirmationCount int64 `json:"required_confirmation_count"`
			} `json:"confirmation_policy"`
		}
	}
	get("/api/v1/networks", &networks)
	listed := map[uuid.UUID]int64{}
	for _, network := range networks.Data {
		if network.Network == "MAINNET" {
			listed[network.ID] = network.ConfirmationPolicy.RequiredConfirmationCount
		}
	}
	if len(listed) != len(approved) {
		t.Fatalf("GET /api/v1/networks lists %v, want %v", listed, approved)
	}
	for network, depth := range approved {
		if listed[network] != depth {
			t.Fatalf("GET /api/v1/networks lists %v, want %v", listed, approved)
		}
	}
	var assets struct {
		Data []struct {
			Standard     string
			Capabilities struct{ Deposit, Withdraw bool }
		}
	}
	get("/api/v1/assets", &assets)
	open := 0
	for _, asset := range assets.Data {
		if asset.Standard != string(models.AssetStandardNative) && asset.Capabilities.Deposit && asset.Capabilities.Withdraw {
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
			main, err := tron.NewWalletManager(generator, nil, nil, models.TronMainnet).GetMainWallet()
			if err != nil {
				t.Fatal(err)
			}
			out[network] = main.GetAddress().String()
			continue
		}
		main, err := evm_wallet.NewWalletManager(generator, nil, nil, network, utils.EthereumCoinType).GetMainWallet()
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

func pilotPayoutPolicy(chainID int64) string {
	return fmt.Sprintf(`{"chain_id":%d,"gas_headroom_bps":12000,"base_fee_headroom_bps":15000,`+
		`"slow_fee_multiplier_bps":10000,"normal_fee_multiplier_bps":12000,"fast_fee_multiplier_bps":15000,`+
		`"maximum_gas_limit":1000000,"maximum_fee_per_gas_atomic":"100000000000",`+
		`"maximum_total_fee_atomic":"1000000000000000"}`, chainID)
}
