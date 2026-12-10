package app_test

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	bip39 "github.com/tyler-smith/go-bip39"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/server"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
	"github.com/devforth/fiatless/application/backend/internal/wallets/tron"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

// Everything a mainnet process holding a known seed and passphrase can say: its log, errors, readiness,
// metrics, API answers and every row the console reads. None may carry either, any seed word, or anything
// derived from them.
func TestAMainnetProcessNeverShowsItsSeed(t *testing.T) {
	application, owner, processLog := app.ComposeMainnetHoldingSeeds(t, app.LeakCheckSeed, app.LeakCheckPassphrase, true)
	ctx := context.Background()
	outputs := map[string]string{}

	var composed []string
	for _, chain := range application.Chains {
		composed = append(composed, chain.Name())
	}
	if !slices.Equal(composed, []string{"EVM (Ethereum/BSC)", "Tron"}) {
		t.Fatalf("mainnet composed %v, want the launch networks' EVM and Tron; left out: %v",
			composed, application.ChainFailures)
	}
	for _, failure := range application.ChainFailures {
		outputs["left out: "+failure.Chain] = failure.Err.Error()
	}
	// Before any payout exists, so no tick signs anything.
	for _, chain := range application.Chains {
		for _, task := range chain.(chains.TaskProvider).Tasks() {
			tick, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := task.Do(tick); err != nil {
				outputs["task "+task.Name] = err.Error()
			}
			cancel()
		}
	}

	router := server.NewRouter(application)
	call := func(method, path, body string) (int, string) {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+app.LeakCheckAPIKey)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("leak-check-%d", len(outputs)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var headers strings.Builder
		_ = response.Header().Write(&headers)
		outputs[method+" "+path] = headers.String() + response.Body.String()
		return response.Code, response.Body.String()
	}
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet).String()
	native := provisioning.DeriveCanonicalAssetID(
		constants.GetEthereumBlockchainID(models.EthereumMainnet), "native").String()
	for _, path := range []string{
		"/livez", "/readyz", "/api/v1/admin/metrics", "/api/v1/networks", "/api/v1/assets",
		"/api/v1/balances?network=" + ethereum, "/api/v1/wallets", "/api/v1/transactions",
		"/api/v1/webhook-endpoints", "/api/v1/webhook-deliveries", "/api/v1/admin/treasury",
	} {
		call(http.MethodGet, path, "")
	}
	walletID := created(t, call, "/api/v1/wallets",
		fmt.Sprintf(`{"network":%q,"external_id":"leak-check","assets":[%q]}`, ethereum, native))
	_, wallet := call(http.MethodGet, "/api/v1/wallets/"+walletID, "")
	var allocated struct {
		Address *string `json:"address"`
	}
	if err := json.Unmarshal([]byte(wallet), &allocated); err != nil || allocated.Address == nil {
		t.Fatalf("the customer address was never derived from the seed: %s", wallet)
	}
	payoutID := created(t, call, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,`+
		`"amount":"0.01","destination":{"address":"0x742d35Cc6634C0532925a3b844Bc454e4438f44e"},`+
		`"fee_policy":"normal","external_id":"mainnet-seed-payout"}`, native))
	call(http.MethodGet, "/api/v1/payouts/"+payoutID, "")

	outputs["database"] = everyRow(t, owner)
	outputs["process log"] = processLog()

	// Not vacuous: each source carries what it exists to say.
	for label, want := range map[string]string{
		"GET /readyz":               "Bitcoin requires BITCOIN_HISTORY_INDEX_URL",
		"database":                  *allocated.Address,
		"process log":               "canonical EVM runtime provisioned",
		"GET /api/v1/admin/metrics": "fiatless_",
	} {
		if !strings.Contains(outputs[label], want) {
			t.Fatalf("%s does not say %q, so its silence about the seed proves nothing:\n%s",
				label, want, outputs[label])
		}
	}
	// The Tron node answers GetNodeInfo as a mainnet node does, so readiness names no flag.
	if strings.Contains(outputs["GET /readyz"], "vm.supportConstant") {
		t.Fatalf("readiness names the Tron node's flags:\n%s", outputs["GET /readyz"])
	}

	requireNoSecret(t, outputs, app.LeakCheckSeed)
	requireNoDerivedSecret(t, outputs)

	// One startup warning per network whose seed this process holds, naming the setting.
	warned := map[string]int{}
	for _, line := range strings.Split(processLog(), "\n") {
		var entry struct{ Level, Msg, Network, Setting string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Level == "WARN" &&
			strings.Contains(entry.Msg, "wallet seed phrase") {
			warned[entry.Network+" "+entry.Setting]++
		}
	}
	want := map[string]int{}
	for network, family := range map[string]string{
		"Ethereum": "ETHEREUM", "BSC": "BSC", "Tron": "TRON",
		"Bitcoin": "BITCOIN", "Solana": "SOLANA", "XRPL": "XRPL",
	} {
		want[network+" "+family+"_WALLET_MNEMONIC"] = 1
	}
	// No network uses that profile, yet its seed is in this process.
	want["dynamic EVM signer profile leak-check LEAK_CHECK_DYNAMIC_WALLET_MNEMONIC"] = 1
	if !maps.Equal(warned, want) {
		t.Fatalf("startup seed warnings = %v, want one per network %v", warned, want)
	}
}

// A mistyped seed is the likeliest mistake; refusing it must name the setting and not echo the seed back.
func TestAMistypedSeedIsRefusedWithoutEchoingIt(t *testing.T) {
	last := app.LeakCheckSeed[strings.LastIndex(app.LeakCheckSeed, " ")+1:]
	mistyped := strings.TrimSuffix(app.LeakCheckSeed, last) + last[:len(last)-1]
	application, _, processLog := app.ComposeMainnetHoldingSeeds(t, mistyped, app.LeakCheckPassphrase, true)
	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, readyz(app.LeakCheckAPIKey))
	outputs := map[string]string{"GET /readyz": response.Body.String(), "process log": processLog()}
	for _, failure := range application.ChainFailures {
		outputs["left out: "+failure.Chain] += failure.Err.Error() + "\n"
	}
	const refusal = "ETHEREUM_WALLET_MNEMONIC is not a BIP39 seed phrase: it must be 12, 15, 18, 21 or 24 " +
		"lower-case words from the BIP39 English list, with a valid checksum; check the value in your secret manager"
	if len(application.Chains) != 0 || !strings.Contains(outputs["GET /readyz"], refusal) {
		t.Fatalf("the mistyped seed was not refused by name: %d chains composed, readiness says %s",
			len(application.Chains), outputs["GET /readyz"])
	}
	requireNoSecret(t, outputs, mistyped)
}

// The first start binds the treasuries this process derives; a later passphrase that derives others halts Ethereum,
// BSC and Tron, and readiness stays ready naming both treasuries of each. Neither says what derives them.
func TestATreasuryHaltNamesNoSecret(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	tronNetwork := constants.GetTronBlockchainID(models.TronMainnet)
	treasuries := func(passphrase string) map[uuid.UUID]string {
		t.Helper()
		generator := wallet.NewBIP44KeyGenerator(app.LeakCheckSeed, passphrase)
		out := map[uuid.UUID]string{}
		for _, network := range []uuid.UUID{ethereum, bsc} {
			main, err := evm_wallet.NewWalletManager(generator, nil, network, utils.EthereumCoinType).GetMainWallet()
			if err != nil {
				t.Fatal(err)
			}
			out[network] = main.GetAddress().String()
		}
		main, err := tron.NewWalletManager(generator, nil, models.TronMainnet).GetMainWallet()
		if err != nil {
			t.Fatal(err)
		}
		out[tronNetwork] = main.GetAddress().String()
		return out
	}
	for name, scenario := range map[string]struct {
		passphrase string
		bound      bool
	}{
		"the first start":    {app.LeakCheckPassphrase, false},
		"another passphrase": {app.LeakCheckPassphrase + "-typo", true},
	} {
		t.Run(name, func(t *testing.T) {
			application, owner, processLog := app.ComposeMainnetHoldingSeeds(t, app.LeakCheckSeed, scenario.passphrase,
				scenario.bound)
			response := httptest.NewRecorder()
			server.NewRouter(application).ServeHTTP(response, readyz(app.LeakCheckAPIKey))
			readiness := response.Body.String()
			outputs := map[string]string{"GET /readyz": readiness, "process log": processLog()}
			for _, failure := range application.ChainFailures {
				outputs["left out: "+failure.Chain] += failure.Err.Error() + "\n"
			}
			var refusals []string
			for _, chain := range application.Chains {
				for _, halt := range chain.(chains.TreasuryHaltReporter).TreasuryHalts() {
					outputs["halted: "+halt.Network] = halt.Error()
					refusals = append(refusals, halt.Error())
				}
			}
			derived, reviewed := treasuries(scenario.passphrase), treasuries(app.LeakCheckPassphrase)
			if !scenario.bound {
				// Not vacuous: each network is bound to the treasury this process derives, and none halts.
				for network, treasury := range derived {
					var stored string
					if err := owner.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`,
						network).Scan(&stored).Error; err != nil || stored != treasury {
						t.Fatalf("the first start bound %s to %q (%v), want %s", network, stored, err, treasury)
					}
				}
				if len(refusals) != 0 {
					t.Fatalf("the first start halted %v", refusals)
				}
			} else {
				// Not vacuous: each network is halted, named with the bound treasury and the one this process derives.
				if len(refusals) != 3 {
					t.Fatalf("halts %q, want Ethereum, BSC and Tron halted", refusals)
				}
				for network, treasury := range derived {
					if want := "bound to treasury " + reviewed[network] + ", and this seed derives " + treasury; !strings.Contains(readiness, want) {
						t.Fatalf("readiness %s does not say %q", readiness, want)
					}
				}
			}
			generator := wallet.NewBIP44KeyGenerator(app.LeakCheckSeed, scenario.passphrase)
			// What a key, the seed or a hash of it would look like; a word or character count of the seed.
			secrets := []string{scenario.passphrase, hex.EncodeToString(bip39.NewSeed(app.LeakCheckSeed, scenario.passphrase))}
			for _, coin := range []uint32{utils.EthereumCoinType, utils.TronCoinType} {
				key, err := generator.CreatePrivateKey(coin, 0, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				secrets = append(secrets, hex.EncodeToString(crypto.FromECDSA(key)))
			}
			digest := sha256.Sum256([]byte(app.LeakCheckSeed))
			secrets = append(secrets, hex.EncodeToString(digest[:]))
			requireNoSecret(t, outputs, app.LeakCheckSeed, secrets...)
			lengths := regexp.MustCompile(fmt.Sprintf(`\b(%d|%d)\b`,
				len(strings.Fields(app.LeakCheckSeed)), len(app.LeakCheckSeed)))
			for _, refusal := range refusals {
				if lengths.MatchString(refusal) {
					t.Errorf("binding refusal %q names the seed's length", refusal)
				}
			}
		})
	}
}

// After the first mainnet start its wallet namespaces exist too. A restart with another passphrase halts, and one with
// a misspelled seed is refused, naming the settings, the bound and derived treasuries and the next step, and never
// what derives them, on Ethereum and on Tron.
func TestAPostLaunchSecretMistakeIsNamedWithoutLeaking(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	tronNetwork := constants.GetTronBlockchainID(models.TronMainnet)
	last := app.LeakCheckSeed[strings.LastIndex(app.LeakCheckSeed, " ")+1:]
	mistyped := strings.TrimSuffix(app.LeakCheckSeed, last) + last[:len(last)-1]
	seedRule := " is not a BIP39 seed phrase: it must be 12, 15, 18, 21 or 24 lower-case words from the BIP39 " +
		"English list, with a valid checksum; check the value in your secret manager"
	for name, mistake := range map[string]struct {
		seed, passphrase string
		// Each network's own refusal.
		refusals map[uuid.UUID]string
		// The seed rules refuse a misspelled word before anything derives, so no treasury is named then.
		namesTreasury bool
	}{
		"another passphrase": {app.LeakCheckSeed, app.LeakCheckPassphrase + "-typo", map[uuid.UUID]string{
			ethereum:    "differs from configured custody identity",
			tronNetwork: "recreate the api with the seed and passphrase that derive the stored one",
		}, true},
		"a misspelled word": {mistyped, app.LeakCheckPassphrase, map[uuid.UUID]string{
			ethereum: "ETHEREUM_WALLET_MNEMONIC" + seedRule, tronNetwork: "TRON_WALLET_MNEMONIC" + seedRule,
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			first, owner, _ := app.ComposeMainnetHoldingSeeds(t, app.LeakCheckSeed, app.LeakCheckPassphrase, true)
			var namespaces int64
			if err := owner.Raw(`SELECT count(*) FROM wallet_meta WHERE blockchain_id IN (?, ?)`, ethereum, tronNetwork).
				Scan(&namespaces).Error; err != nil || namespaces != 2 || slices.ContainsFunc(first.ChainFailures,
				func(failure app.ChainFailure) bool {
					return slices.Contains(failure.Networks, ethereum) || slices.Contains(failure.Networks, tronNetwork)
				}) {
				t.Fatalf("the first start did not compose Ethereum and Tron (%d namespaces, %v): %v", namespaces, err,
					first.ChainFailures)
			}
			for _, family := range []string{"ETHEREUM", "TRON"} {
				t.Setenv(family+"_WALLET_MNEMONIC", mistake.seed)
				t.Setenv(family+"_WALLET_PASSPHRASE", mistake.passphrase)
			}
			application, processLog := app.RestartMainnet(t)
			response := httptest.NewRecorder()
			server.NewRouter(application).ServeHTTP(response, readyz(app.LeakCheckAPIKey))
			outputs := map[string]string{"GET /readyz": response.Body.String(), "process log": processLog()}
			refusals := map[uuid.UUID]string{}
			for _, failure := range application.ChainFailures {
				outputs["left out: "+failure.Chain] += failure.Err.Error() + "\n"
				for network := range mistake.refusals {
					if slices.Contains(failure.Networks, network) {
						refusals[network] += failure.Err.Error()
					}
				}
			}
			for _, chain := range application.Chains {
				for _, halt := range chain.(chains.TreasuryHaltReporter).TreasuryHalts() {
					outputs["halted: "+halt.Network] = halt.Error()
					refusals[halt.BlockchainID] += halt.Error()
				}
			}
			treasuries := func(passphrase string) map[uuid.UUID]string {
				generator := wallet.NewBIP44KeyGenerator(app.LeakCheckSeed, passphrase)
				evm, err := evm_wallet.NewWalletManager(generator, nil, ethereum, utils.EthereumCoinType).GetMainWallet()
				if err != nil {
					t.Fatal(err)
				}
				tronMain, err := tron.NewWalletManager(generator, nil, models.TronMainnet).GetMainWallet()
				if err != nil {
					t.Fatal(err)
				}
				return map[uuid.UUID]string{ethereum: evm.GetAddress().String(), tronNetwork: tronMain.GetAddress().String()}
			}
			bound, derived := treasuries(app.LeakCheckPassphrase), treasuries(mistake.passphrase)
			for network, refusal := range mistake.refusals {
				family := map[uuid.UUID]string{ethereum: "ETHEREUM", tronNetwork: "TRON"}[network]
				wants := []string{refusal, family + "_WALLET_MNEMONIC"}
				if mistake.namesTreasury {
					wants = append(wants, family+"_WALLET_PASSPHRASE", `"`+bound[network]+`"`, `"`+derived[network]+`"`,
						"https://devforth.github.io/fiatless/operate/install/launch-checklist#bind-treasuries")
				}
				for _, want := range wants {
					if !strings.Contains(refusals[network], want) {
						t.Fatalf("%s's refusal %q does not say %q", family, refusals[network], want)
					}
				}
			}
			// Both secrets: each passphrase, the BIP39 seed and index-0 keys of each that derives, each seed's hash.
			secrets := []string{mistake.passphrase}
			combinations := [][2]string{{app.LeakCheckSeed, app.LeakCheckPassphrase}, {mistake.seed, mistake.passphrase}}
			for _, combination := range combinations {
				digest := sha256.Sum256([]byte(combination[0]))
				secrets = append(secrets, hex.EncodeToString(digest[:]))
				seed, err := bip39.NewSeedWithErrorChecking(combination[0], combination[1])
				if err != nil {
					continue
				}
				secrets = append(secrets, hex.EncodeToString(seed))
				for _, coin := range []uint32{utils.EthereumCoinType, utils.TronCoinType} {
					key, err := wallet.NewBIP44KeyGenerator(combination[0], combination[1]).CreatePrivateKey(coin, 0, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					secrets = append(secrets, hex.EncodeToString(crypto.FromECDSA(key)))
				}
			}
			requireNoSecret(t, outputs, app.LeakCheckSeed, secrets...)
			requireNoSecret(t, outputs, mistake.seed)
			// The seed rule's own word counts are not the seed's.
			lengths := regexp.MustCompile(fmt.Sprintf(`\b(%d|%d)\b`, len(strings.Fields(mistake.seed)), len(mistake.seed)))
			for network, refusal := range refusals {
				if lengths.MatchString(strings.ReplaceAll(refusal, "12, 15, 18, 21 or 24", "")) {
					t.Errorf("the refusal on %s %q names the seed's length", network, refusal)
				}
			}
		})
	}
}

// Mainnet leaves out every chain whose seed a standard wallet would not restore, or a published one, by name.
func TestAMainnetSeedAWalletWouldNotRestoreIsLeftOutByName(t *testing.T) {
	const public = "test test test test test test test test test test test junk"
	for name, tc := range map[string]struct{ seed, refusal string }{
		"one word per line": {strings.Join(strings.Fields(app.LeakCheckSeed), "\n"),
			"must be its words separated by single spaces; check the value in your secret manager"},
		"a public phrase": {public, "is a public test phrase; generate a fresh seed offline"},
	} {
		t.Run(name, func(t *testing.T) {
			application, _, processLog := app.ComposeMainnetHoldingSeeds(t, tc.seed, app.LeakCheckPassphrase, true)
			response := httptest.NewRecorder()
			server.NewRouter(application).ServeHTTP(response, readyz(app.LeakCheckAPIKey))
			readiness := response.Body.String()
			if len(application.Chains) != 0 {
				t.Fatalf("mainnet composed %d chains on that seed", len(application.Chains))
			}
			for _, family := range []string{"ETHEREUM", "BSC", "TRON", "BITCOIN", "SOLANA", "XRPL"} {
				if !strings.Contains(readiness, family+"_WALLET_MNEMONIC "+tc.refusal) {
					t.Errorf("readiness does not refuse %s_WALLET_MNEMONIC by name: %s", family, readiness)
				}
			}
			if tc.seed != public {
				requireNoSecret(t, map[string]string{"GET /readyz": readiness, "process log": processLog()}, tc.seed)
			}
		})
	}
}

// The seed, hashes of the phrase and passphrase, and keys derived from them, as hex, base64 or extended keys.
func requireNoDerivedSecret(t *testing.T, outputs map[string]string) {
	t.Helper()
	secrets, treasury := derivedSecrets(t, app.LeakCheckSeed, app.LeakCheckPassphrase)
	// Not vacuous: these are the process's own keys, so its treasury address is in the database.
	if !strings.Contains(strings.ToLower(outputs["database"]), strings.ToLower(treasury)) {
		t.Fatalf("the derived treasury %s is not the process's: the secrets would prove nothing", treasury)
	}
	for label, text := range outputs {
		lowered := strings.ToLower(text)
		for name, secret := range secrets {
			if strings.Contains(lowered, strings.ToLower(secret)) {
				t.Errorf("%s carries the %s", label, name)
			}
		}
	}
}

func derivedSecrets(t *testing.T, mnemonic, passphrase string) (map[string]string, string) {
	t.Helper()
	secrets := map[string]string{}
	add := func(label string, raw []byte) {
		secrets[label+" as hex"] = hex.EncodeToString(raw)
		secrets[label+" as base64"] = base64.StdEncoding.EncodeToString(raw)
		secrets[label+" as base64url"] = base64.RawURLEncoding.EncodeToString(raw)
	}
	seed := bip39.NewSeed(mnemonic, passphrase)
	add("BIP39 seed", seed)
	for label, text := range map[string]string{"phrase": mnemonic, "passphrase": passphrase} {
		s1, s256, s512, m5 := sha1.Sum([]byte(text)), sha256.Sum256([]byte(text)),
			sha512.Sum512([]byte(text)), md5.Sum([]byte(text))
		add(label+" bytes", []byte(text))
		add(label+" sha1", s1[:])
		add(label+" sha256", s256[:])
		add(label+" sha512", s512[:])
		add(label+" md5", m5[:])
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	secrets["master xprv"] = master.String()
	var treasury string
	for _, coin := range []uint32{60, 195} {
		account := master
		for _, index := range []uint32{44, coin, 0} {
			if account, err = account.Derive(hdkeychain.HardenedKeyStart + index); err != nil {
				t.Fatal(err)
			}
		}
		secrets[fmt.Sprintf("account xprv of coin %d", coin)] = account.String()
		external, err := account.Derive(0)
		if err != nil {
			t.Fatal(err)
		}
		for index := uint32(0); index < 64; index++ {
			key, err := external.Derive(index)
			if err != nil {
				t.Fatal(err)
			}
			private, err := key.ECPrivKey()
			if err != nil {
				t.Fatal(err)
			}
			add(fmt.Sprintf("private key of coin %d index %d", coin, index), private.Serialize())
			if coin == 60 && index == 0 {
				signer, err := utils.NewECDSAKeyFromBip32Key(key)
				if err != nil {
					t.Fatal(err)
				}
				treasury = crypto.PubkeyToAddress(signer.PublicKey).Hex()
			}
		}
	}
	return secrets, treasury
}

func requireNoSecret(t *testing.T, outputs map[string]string, seed string, derived ...string) {
	t.Helper()
	secrets := append(append(strings.Fields(seed), seed, app.LeakCheckPassphrase), derived...)
	for label, text := range outputs {
		for _, secret := range secrets {
			if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(secret) + `\b`).MatchString(text) {
				t.Errorf("%s says %q, from the seed or its passphrase", label, secret)
			}
		}
	}
}

func created(t *testing.T, call func(method, path, body string) (int, string), path, body string) string {
	t.Helper()
	status, answer := call(http.MethodPost, path, body)
	var resource struct {
		ID string `json:"id"`
	}
	// A wallet answers 201 with its address, a payout 202 while it waits to be sent.
	if (status != http.StatusCreated && status != http.StatusAccepted) || json.Unmarshal([]byte(answer), &resource) != nil ||
		resource.ID == "" {
		t.Fatalf("POST %s on mainnet = %d %s, want 201 or 202 with an id", path, status, answer)
	}
	return resource.ID
}

// The console reads only the database and the API, so every stored row stands in for it.
func everyRow(t *testing.T, owner *gorm.DB) string {
	t.Helper()
	var tables []string
	if err := owner.Raw(`
		SELECT quote_ident(table_name) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY 1
	`).Scan(&tables).Error; err != nil || len(tables) == 0 {
		t.Fatalf("list the tables (%d): %v", len(tables), err)
	}
	var dump strings.Builder
	for _, table := range tables {
		var rows []string
		if err := owner.Raw(`SELECT row_to_json(r)::text FROM ` + table + ` AS r`).Scan(&rows).Error; err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		dump.WriteString(table + "\n" + strings.Join(rows, "\n") + "\n")
	}
	return dump.String()
}
