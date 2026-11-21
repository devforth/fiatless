package chains

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	bitcoinsync "fiatless/internal/chainsync/bitcoin"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	historybitcoin "fiatless/internal/historybackfill/bitcoin"
	historyxrpl "fiatless/internal/historybackfill/xrpl"
	"fiatless/internal/xrploutbound"
	bitcoin_client "fiatless/pkg/blockchains/bitcoin/client"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/services/esplora"
	"fiatless/pkg/services/etherscan"
	"fiatless/pkg/services/tronscan"
)

// Every node, index and explorer client, built as composition builds it, on a URL whose path carries a provider
// key: its errors never show the key (round 29 SEC-R29-SECRETS-01, Codex B-07: they reached the api log,
// task_health.last_error and the console's Observer role), and it follows no redirect (Codex B-06).
func TestNoNodeClientShowsItsURLKeyOrFollowsARedirect(t *testing.T) {
	const key = "provider-key-5e1f"
	ctx := context.Background()
	calls := map[string]func(base string) error{
		"Bitcoin node (BITCOIN_NODE_URL)": func(base string) error {
			node, err := bitcoinsync.NewNodeClient(bitcoinsync.NodeConfig{Endpoint: base})
			if err != nil {
				return err
			}
			_, err = node.BlockCount(ctx)
			return err
		},
		"Bitcoin wallet client (BITCOIN_NODE_URL)": func(base string) error {
			client, err := bitcoin_client.NewBitcoinClient(base, 0)
			if err != nil {
				return err
			}
			_, err = client.GetBlockCount()
			return err
		},
		"Esplora (BITCOIN_HISTORY_INDEX_URL)": func(base string) error {
			_, err := esplora.NewClient(base, 0, nil).TipHeight(ctx)
			return err
		},
		"Esplora discovery (BITCOIN_HISTORY_INDEX_URL)": func(base string) error {
			discovery, err := historybitcoin.NewEsploraDiscovery(base, 0)
			if err != nil {
				return err
			}
			_, err = discovery.BlockHashAt(ctx, 1)
			return err
		},
		"XRPL scanner (XRPL_NODE_URL)": func(base string) error {
			source, err := chainxrpl.NewSource(chainxrpl.SourceConfig{URL: base,
				Client: xrplReadClient(0, xrplNodeTimeout)})
			if err != nil {
				return err
			}
			_, err = source.NetworkID(ctx)
			return err
		},
		"XRPL payouts (XRPL_NODE_URL)": func(base string) error {
			node, err := xrploutbound.NewNodeRPC(base, &http.Client{Transport: httpclient.NewRateLimitedTransport(0, nil)})
			if err != nil {
				return err
			}
			_, err = node.ValidatedLedger(ctx)
			return err
		},
		"XRPL history (XRPL_NODE_URL)": func(base string) error {
			discovery, err := historyxrpl.NewNodeDiscovery(base, xrplReadClient(0, xrplNodeTimeout))
			if err != nil {
				return err
			}
			_, err = discovery.LedgersForAccount(ctx, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", 1, 2, nil, 10)
			return err
		},
		"Solana (SOLANA_NODE_URL)": func(base string) error {
			_, err := solana_client.NewRPC(base, 0).GetSlot(ctx, "")
			return err
		},
		"Tronscan (TRONSCAN_BASE_URL)": func(base string) error {
			_, _, err := tronscan.NewClient(base, "", 0, nil).BlockByNumber(ctx, 1)
			return err
		},
		"Etherscan (ETHERSCAN_BASE_URL)": func(base string) error {
			_, err := etherscan.NewClient(base, "api-key", 0, nil).ListNormalTransactions(ctx, 1,
				"0x1111111111111111111111111111111111111111", 0, 1, 0, 0)
			return err
		},
		"EVM node (ETHEREUM_NODE_URL)": func(base string) error {
			node, err := eth_client.NewRestrictedEthereumClient(base, 0, true)
			if err != nil {
				return err
			}
			defer node.Close()
			_, err = node.BlockNumber(ctx)
			return err
		},
	}

	var followed atomic.Int64
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer internal.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/latest/meta-data", http.StatusTemporaryRedirect)
	}))
	defer redirecting.Close()

	for name, call := range calls {
		err := call("http://127.0.0.1:1/" + key)
		if err == nil || strings.Contains(err.Error(), key) {
			t.Errorf("%s on a closed port: %v, want a failure that does not show the key", name, err)
		}
		err = call(redirecting.URL + "/" + key)
		if !errors.Is(err, httpclient.ErrRedirectRefused) || strings.Contains(err.Error(), key) {
			t.Errorf("%s answered with a redirect: %v, want ErrRedirectRefused and no key shown", name, err)
		}
	}
	if followed.Load() != 0 {
		t.Fatalf("%d redirects reached the internal service", followed.Load())
	}
}
