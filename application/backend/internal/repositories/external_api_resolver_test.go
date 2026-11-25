package repositories_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The production catalog: every chain's mainnet and test network, sharing one code per chain.
func seededCatalog(t *testing.T) *gorm.DB {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(db)); err != nil {
		t.Fatalf("seed the catalog: %v", err)
	}
	return db
}

// A code names the one network of that code this install runs, in any case; an id passes as sent.
func TestANetworkCodeNamesTheNetworkThisInstallRuns(t *testing.T) {
	t.Parallel()
	db := seededCatalog(t)
	nile, bitcoin := uuid.MustParse(constants.TronNileBlockchainID), uuid.MustParse(constants.BitcoinSignetBlockchainID)
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{nile, bitcoin}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Tron's mainnet row has the code too: the networks this install runs decide, never the first row.
	for code, want := range map[string]uuid.UUID{"tron": nile, "TRON": nile, "Bitcoin": bitcoin} {
		if got, err := store.ResolveNetwork(ctx, "network", code); err != nil || got != want {
			t.Fatalf("network %q = %s, %v; want %s", code, got, err, want)
		}
	}
	for _, code := range []string{"ethereum", "dogecoin", "tron "} {
		_, err := store.ResolveNetwork(ctx, "network", code)
		requireFieldError(t, "the code "+code, err, "network", repositories.ErrExternalAPIInvalid)
		if !strings.Contains(err.Error(), "network names no network this install runs") {
			t.Fatalf("the code %q is refused as %v", code, err)
		}
	}
	// An id is the caller's: the list it filters refuses one naming nothing, as before codes.
	unknown := uuid.New()
	if got, err := store.ResolveNetwork(ctx, "network", unknown.String()); err != nil || got != unknown {
		t.Fatalf("an id = %s, %v; want it as sent", got, err)
	}
	_, err = store.ResolveNetwork(ctx, "network", uuid.Nil.String())
	requireFieldError(t, "the zero id", err, "network", repositories.ErrExternalAPIInvalid)
}

// An asset's code is its coin's, in any case, within the request's network when it names one; a code naming no asset
// or several is refused, and an ambiguous one names its candidates.
func TestAnAssetCodeNamesOneAssetOrIsRefusedWithItsCandidates(t *testing.T) {
	t.Parallel()
	db := seededCatalog(t)
	bsc, nile := uuid.MustParse(constants.BSCTestnetBlockchainID), uuid.MustParse(constants.TronNileBlockchainID)
	// Not run here: its BNB must not make the code ambiguous.
	bscMainnet := uuid.MustParse(constants.BSCMainnetBlockchainID)
	asset := seedCatalogAssets(t, db, map[string]catalogAsset{
		"bsc native":  {bsc, "bnb", "native", models.AssetStandardNative, `{"kind":"native"}`},
		"bsc mainnet": {bscMainnet, "bnb", "native", models.AssetStandardNative, `{"kind":"native"}`},
		"bsc usdt": {bsc, "usdt", "evm:erc20:0x00000000000000000000000000000000000000a1", models.AssetStandardEVMERC20,
			`{"contract_address":"0x00000000000000000000000000000000000000a1"}`},
		"nile usdt": {nile, "usdt", "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", models.AssetStandardTronTRC20,
			`{"contract_address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}`},
		"bsc usdc": {bsc, "usdc", "evm:erc20:0x00000000000000000000000000000000000000c1", models.AssetStandardEVMERC20,
			`{"contract_address":"0x00000000000000000000000000000000000000c1"}`},
		"bsc bridged usdc": {bsc, "usdc", "evm:erc20:0x00000000000000000000000000000000000000c2", models.AssetStandardEVMERC20,
			`{"contract_address":"0x00000000000000000000000000000000000000c2"}`},
	})
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{bsc, nile}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, resolved := range []struct {
		code    string
		network *uuid.UUID
		want    uuid.UUID
	}{
		{"BNB", nil, asset["bsc native"]},
		{"usdt", &bsc, asset["bsc usdt"]},
		{"USDT", &nile, asset["nile usdt"]},
	} {
		if got, err := store.ResolveAsset(ctx, "asset", resolved.code, resolved.network); err != nil || got != resolved.want {
			t.Fatalf("asset %q = %s, %v; want %s", resolved.code, got, err, resolved.want)
		}
	}
	for _, refused := range []struct {
		code       string
		network    *uuid.UUID
		candidates []uuid.UUID
	}{
		{"usdt", nil, []uuid.UUID{asset["bsc usdt"], asset["nile usdt"]}},
		{"usdc", &bsc, []uuid.UUID{asset["bsc usdc"], asset["bsc bridged usdc"]}},
		{"usdt", &bscMainnet, nil},
		{"doge", nil, nil},
	} {
		_, err := store.ResolveAsset(ctx, "asset", refused.code, refused.network)
		requireFieldError(t, "the code "+refused.code, err, "asset", repositories.ErrExternalAPIInvalid)
		for _, candidate := range refused.candidates {
			if !strings.Contains(err.Error(), candidate.String()) {
				t.Fatalf("the ambiguous %q is refused as %v, which does not name %s", refused.code, err, candidate)
			}
		}
		if len(refused.candidates) == 0 && !strings.Contains(err.Error(), "asset names no asset this install runs") {
			t.Fatalf("the code %q is refused as %v", refused.code, err)
		}
	}
	if got, err := store.ResolveAsset(ctx, "asset", asset["bsc mainnet"].String(), nil); err != nil ||
		got != asset["bsc mainnet"] {
		t.Fatalf("an id = %s, %v; want it as sent", got, err)
	}
}

// Each network says its family, its name with a test network's own, its fee coin, whether its coins are real and its
// count; one without a count head is not listed.
func TestTheNetworkCatalogNamesEachNetworkAsAMerchantReadsIt(t *testing.T) {
	t.Parallel()
	db := seededCatalog(t)
	nile, sepolia := uuid.MustParse(constants.TronNileBlockchainID), uuid.MustParse(constants.EthereumSepoliaBlockchainID)
	bsc, ethereum := uuid.MustParse(constants.BSCTestnetBlockchainID), uuid.MustParse(constants.EthereumMainnetBlockchainID)
	signet := uuid.MustParse(constants.BitcoinSignetBlockchainID)
	// An EVM network the operator added: its environment is in meta, its name is its own.
	amoy := constants.DeriveBlockchainID("evm-80002")
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, 'evm-80002-native', 'POL', 'POL', true)`,
		constants.DeriveCoinID("evm-80002-native"))
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, 'evm-80002', 'Polygon Amoy', 'AMOY', ?, true)`, constants.DeriveChainID("evm-80002"),
		constants.DeriveCoinID("evm-80002-native"))
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network, meta)
		VALUES (?, ?, 'Polygon Amoy', 'AMOY', 'EVM', '{"environment": "testnet"}')`, amoy, constants.DeriveChainID("evm-80002"))
	for network, required := range map[uuid.UUID]int64{nile: 19, sepolia: 64, bsc: 3, ethereum: 64, amoy: 12} {
		seedCountHead(t, db, network, required)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{nile, sepolia, bsc, ethereum, signet, amoy}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]repositories.ExternalNetworkRecord{}
	for _, network := range listed {
		network.CreatedAt = time.Time{}
		got[network.ID] = network
	}
	explorer := func(template string) *string { return &template }
	want := map[uuid.UUID]repositories.ExternalNetworkRecord{
		nile: {ID: nile, Code: "tron", Family: "tron", Name: "TRON Nile", NativeSymbol: "TRX", Testnet: true,
			ExplorerURL: explorer("https://nile.tronscan.org/#/transaction/{{tx_id}}"), RequiredConfirmations: 19},
		sepolia: {ID: sepolia, Code: "ethereum", Family: "evm", Name: "Ethereum Sepolia", NativeSymbol: "ETH", Testnet: true,
			ExplorerURL: explorer("https://sepolia.etherscan.io/tx/{{tx_id}}"), RequiredConfirmations: 64},
		// The network row's symbol is BSC; the coin its fees are paid in is BNB.
		bsc: {ID: bsc, Code: "bsc", Family: "evm", Name: "BNB Smart Chain Testnet", NativeSymbol: "BNB", Testnet: true,
			ExplorerURL: explorer("https://testnet.bscscan.com/tx/{{tx_id}}"), RequiredConfirmations: 3},
		ethereum: {ID: ethereum, Code: "ethereum", Family: "evm", Name: "Ethereum", NativeSymbol: "ETH", Testnet: false,
			ExplorerURL: explorer("https://etherscan.io/tx/{{tx_id}}"), RequiredConfirmations: 64},
		amoy: {ID: amoy, Code: "evm-80002", Family: "evm", Name: "Polygon Amoy", NativeSymbol: "POL", Testnet: true,
			RequiredConfirmations: 12},
	}
	if len(got) != len(want) {
		t.Fatalf("listed %d networks, want %d (Bitcoin Signet has no count head): %+v", len(got), len(want), listed)
	}
	for id, network := range want {
		if listed, ok := got[id]; !ok || !reflect.DeepEqual(listed, network) {
			t.Fatalf("network %s = %+v\nwant %+v", network.Code, listed, network)
		}
	}
}

type catalogAsset struct {
	network  uuid.UUID
	coin     string
	key      string
	standard models.AssetStandard
	identity string
}

// Each asset by name, at revision 1 of its network.
func seedCatalogAssets(t *testing.T, db *gorm.DB, assets map[string]catalogAsset) map[string]uuid.UUID {
	t.Helper()
	ids := map[string]uuid.UUID{}
	revisions := map[uuid.UUID]bool{}
	for name, asset := range assets {
		if !revisions[asset.network] {
			revisions[asset.network] = true
			if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
				BlockchainID: asset.network, Revision: 1, Manifest: datatypes.JSON(`[]`), AssetCount: 0,
				ContentHash: "sha256:resolver-" + asset.network.String(), CreatedBy: "resolver-test",
				ActivatedAt: time.Now().UTC(),
			}).Error; err != nil {
				t.Fatalf("seed %s's revision: %v", name, err)
			}
		}
		decimals := 6
		ids[name] = uuid.New()
		if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
			ID: ids[name], CoinID: constants.DeriveCoinID(asset.coin), BlockchainID: asset.network, AssetKey: asset.key,
			Standard: asset.standard, AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON(asset.identity), RegisteredRevision: 1,
		}).Error; err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		verified := int64(0)
		if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
			ChainAssetID: ids[name], BlockchainID: asset.network, State: models.ChainAssetStateActive,
			AllowlistRevision: 1, VerifiedPosition: &verified, Verification: datatypes.JSON(`{"source":"resolver-test"}`),
		}).Error; err != nil {
			t.Fatalf("seed %s's state: %v", name, err)
		}
	}
	return ids
}

// A code filters the list in any case and may list several assets of one network; a code no coin has is refused.
func TestAnAssetListFindsACodeInAnyCaseAndRefusesOneNoCoinHas(t *testing.T) {
	t.Parallel()
	db := seededCatalog(t)
	bsc, nile := uuid.MustParse(constants.BSCTestnetBlockchainID), uuid.MustParse(constants.TronNileBlockchainID)
	asset := seedCatalogAssets(t, db, map[string]catalogAsset{
		"bsc native": {bsc, "bnb", "native", models.AssetStandardNative, `{"kind":"native"}`},
		"bsc usdc": {bsc, "usdc", "evm:erc20:0x00000000000000000000000000000000000000c1", models.AssetStandardEVMERC20,
			`{"contract_address":"0x00000000000000000000000000000000000000c1"}`},
		"bsc bridged usdc": {bsc, "usdc", "evm:erc20:0x00000000000000000000000000000000000000c2", models.AssetStandardEVMERC20,
			`{"contract_address":"0x00000000000000000000000000000000000000c2"}`},
		"nile usdt": {nile, "usdt", "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", models.AssetStandardTronTRC20,
			`{"contract_address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}`},
	})
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{bsc, nile}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	listed, err := store.ListAssets(ctx, repositories.AssetListQuery{Code: "USDC", NetworkID: &bsc, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := map[uuid.UUID]string{}
	for _, record := range listed {
		found[record.ID] = record.Code + "@" + record.Network
	}
	if want := map[uuid.UUID]string{asset["bsc usdc"]: "usdc@bsc", asset["bsc bridged usdc"]: "usdc@bsc"}; !reflect.DeepEqual(found, want) {
		t.Fatalf("USDC on BSC lists %v, want both USDC assets with their codes", found)
	}
	// A coin with no asset here is an empty page, not a refusal: the code names a coin.
	if listed, err := store.ListAssets(ctx, repositories.AssetListQuery{Code: "usdt", NetworkID: &bsc, Limit: 10}); err != nil ||
		len(listed) != 0 {
		t.Fatalf("USDT on BSC = %v, %v; want an empty page", listed, err)
	}
	_, err = store.ListAssets(ctx, repositories.AssetListQuery{Code: "doge", Limit: 10})
	requireFieldError(t, "a code no coin has", err, "code", repositories.ErrExternalAPIInvalid)
}
