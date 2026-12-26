package chains

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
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
			return composedChain{networkID: chain.bundle.NetworkID(), module: chain}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			chain := testCase.build(t, db)
			for range 2 {
				if err := chain.history(t).Do(context.Background()); err != nil {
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
