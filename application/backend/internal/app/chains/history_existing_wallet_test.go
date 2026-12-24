package chains

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A treasury whose history no provider can prove is named at once, for the console and the CLI to ask for a Count; one
// that only lacks its index waits for it.
func TestATreasuryWithNoWalkIsNamedOnlyWhereNoneCouldProveIt(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, status, code string
		build              func(*testing.T, *gorm.DB) composedChain
	}{
		{name: "solana", status: "failed", code: historybackfill.MainWalletUncertifiableCode, build: composedSolanaChain},
		{name: "tron without Tronscan", status: "pending", build: func(t *testing.T, db *gorm.DB) composedChain {
			t.Helper()
			seedBuiltinBindingNetworks(t, db)
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"data":[{"number":0,"hash":"` + tronMainnetGenesis + `"}]}`))
			}))
			t.Cleanup(index.Close)
			chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
				map[string]string{"TRONSCAN_BASE_URL": index.URL})
			if err != nil {
				t.Fatalf("provision Tron beside another network's Tronscan: %v", err)
			}
			return composedChain{networkID: chain.bundle.NetworkID(), history: chain.bundle.HistoryTask().Do}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			chain := testCase.build(t, db)
			for range 2 {
				if err := chain.history(context.Background()); err != nil {
					t.Fatalf("history cycle: %v", err)
				}
			}
			var treasury struct{ Status, Code string }
			if err := db.Raw(`
				SELECT history_sync_status AS status, COALESCE(history_sync_failure_code, '') AS code
				  FROM wallet_meta WHERE blockchain_id = ?`, chain.networkID).Scan(&treasury).Error; err != nil ||
				treasury.Status != testCase.status || treasury.Code != testCase.code {
				t.Fatalf("the treasury's history is %+v (%v), want %q %q", treasury, err, testCase.status, testCase.code)
			}
		})
	}
}

const (
	xrplTestAddress    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplTestLedgerHash = "0x1a00000000000000000000000000000000000000000000000000000000000000"
)

func seedHistoryNetwork(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	code, name string, network models.BlockchainNetwork, decimals int,
) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID, assetID := uuid.New(), uuid.New(), uuid.New()
	symbol := strings.ToUpper(code[:3])
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: code + "-" + uuid.NewString(), Name: name,
		Symbol: symbol, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: code + "-" + uuid.NewString(), Name: name,
		Symbol: symbol, NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: name, Symbol: symbol,
		Network: network, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	// Revisions are immutable and the writer refuses unlisted assets, so the asset is in the manifest from the start.
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1,
		Manifest:    datatypes.JSON(nativeManifest(assetID, decimals)),
		ContentHash: "sha256:history-" + networkID.String(),
		CreatedBy:   "history-enrollment-test", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed allowlist revision: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: "atomic_integer",
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed native asset: %v", err)
	}
	policyID := uuid.New()
	required := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: networkID, Version: 1,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "history-enrollment-test", ChangeReason: "history enrollment fixture",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy head: %v", err)
	}
}

func seedActiveDepositWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, addressType, address string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	// One wallet_meta per network: reuse the row a real Init already created.
	var existing models.WalletMeta
	switch err := db.Where("blockchain_id = ?", networkID).First(&existing).Error; {
	case err == nil:
		metaID = existing.ID
	case errors.Is(err, gorm.ErrRecordNotFound):
		testutil.SeedCustodyRoot(t, db, metaID, networkID, address)
	default:
		t.Fatalf("read wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, DerivationIndex: 1,
		DerivationPath: "m/44'/0'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attachedWalletID, actualType, actualAddress := walletID, addressType, address
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: networkID,
		ExternalID:        "history-" + walletID.String(),
		ActualAddressType: &actualType, Address: &actualAddress, WalletID: &attachedWalletID,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "history-enrollment-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	return walletID
}

func seedHistoryCheckpoint(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, stream, hash string,
) {
	t.Helper()
	now := time.Now().UTC()
	blockHash := hash
	position := int64(1000)
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: stream,
		NextPosition: position + 1, LastBlockHash: &blockHash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &blockHash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}

// Full shape: runtimeassets refuses unknown or missing fields.
func nativeManifest(assetID uuid.UUID, decimals int) []byte {
	entry := map[string]any{
		"asset_id":     assetID.String(),
		"asset_key":    "native",
		"standard":     string(models.AssetStandardNative),
		"amount_model": "atomic_integer",
		"decimals":     decimals,
		"identity":     map[string]any{"kind": "native"},
	}
	encoded, err := json.Marshal([]any{entry})
	if err != nil {
		panic(err)
	}
	return encoded
}

// Over an index that knows no transaction of any address.
func provisionedBitcoinChain(t *testing.T, db *gorm.DB) *bitcoinChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	genesis := bitcoinruntime.SignetReference +
		strings.Repeat("a", 64-len(bitcoinruntime.SignetReference))

	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(path, "/txs/chain") || strings.Contains(path, "/txs/chain/"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(path, "/blocks/tip/height"):
			_, _ = w.Write([]byte(strconv.Itoa(bitcoinNodeTip)))
		case strings.HasPrefix(path, "/block-height/"):
			height, err := strconv.ParseUint(strings.TrimPrefix(path, "/block-height/"), 10, 64)
			if err != nil {
				http.Error(w, "bad height", http.StatusBadRequest)
				return
			}
			// The node's hash: an Esplora left at its mainnet default would truthfully report no signet history.
			_, _ = w.Write([]byte(bitcoinNodeHash(genesis, height)))
		case strings.HasPrefix(path, "/address/"):
			_, _ = w.Write([]byte(`{"chain_stats":{"tx_count":0}}`))
		default:
			http.Error(w, "unexpected index path "+path, http.StatusNotFound)
		}
	}))
	t.Cleanup(index.Close)

	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_HISTORY_INDEX_URL": index.URL,
	})
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision testnet Bitcoin: %v", err)
	}
	return chain
}
