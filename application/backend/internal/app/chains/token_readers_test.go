package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

const erc20Contract = "0x55d398326f99059ff775485246999027b3197955"

// An EVM node on chainID whose every address holds a token answering decimals() with decimals.
func erc20Node(t *testing.T, chainID int64, decimals int) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result := `"0x"`
		switch request.Method {
		case "eth_chainId":
			result = fmt.Sprintf(`"0x%x"`, chainID)
		case "eth_getCode":
			result = `"0x6080"`
		case "eth_call":
			var call struct {
				Data string `json:"data"`
			}
			if len(request.Params) > 0 && json.Unmarshal(request.Params[0], &call) == nil &&
				call.Data == "0x"+tokenmeta.SelectorDecimals {
				result = fmt.Sprintf(`"0x%064x"`, decimals)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func readDecimals(t *testing.T, network uuid.UUID) (int, error) {
	t.Helper()
	reader, release, err := TokenReaders(config.ModeTestnet)(context.Background(), network)
	if err != nil {
		return 0, err
	}
	defer release()
	described, err := reader.Describe(context.Background(), erc20Contract)
	if err != nil {
		t.Fatalf("describe through the reader of %s: %v", network, err)
	}
	return described.Decimals, nil
}

// BSC's stablecoins carry 18 decimals where Ethereum's carry 6: each network is read through its own node.
func TestTheCLIReadsATokenThroughTheNodeOfTheNetworkItLists(t *testing.T) {
	t.Setenv("ETHEREUM_NODE_URL", erc20Node(t, 11155111, 6))
	t.Setenv("BSC_NODE_URL", erc20Node(t, 97, 18))
	added := addEVMNetwork(t, addedChainID, erc20Node(t, addedChainID, 9), nil)
	for network, want := range map[uuid.UUID]int{
		chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia): 6,
		chainids.GetBSCBlockchainID(models.BSCTestnet):                  18,
		added: 9,
	} {
		if got, err := readDecimals(t, network); err != nil || got != want {
			t.Fatalf("decimals read for %s = %d (%v), want %d", network, got, err, want)
		}
	}
}

func openReader(t *testing.T, network uuid.UUID) error {
	t.Helper()
	_, release, err := TokenReaders(config.ModeTestnet)(context.Background(), network)
	if err == nil {
		release()
	}
	return err
}

// A node on another network would describe another contract at the same address.
func TestTheCLIRefusesANodeThatServesAnotherNetwork(t *testing.T) {
	t.Setenv("BSC_NODE_URL", erc20Node(t, 56, 18))
	t.Setenv("TRON_NODE_ADDRESS", startTronCompositionNode(t, tronruntime.MainnetReference))
	t.Setenv("SOLANA_NODE_URL", solanaMainnetCompositionNode(t))
	for network, want := range map[uuid.UUID]string{
		chainids.GetBSCBlockchainID(models.BSCTestnet):       "BSC_NODE_URL: EVM RPC chain ID 56 differs from configured 97",
		chainids.GetTronBlockchainID(models.TronTestnetNile): tronruntime.ErrNetworkMismatch.Error(),
		chainids.GetSolanaBlockchainID(models.SolanaDevnet):  solanaruntime.ErrNetworkMismatch.Error(),
	} {
		if err := openReader(t, network); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("reader of %s over a node on another network: %v, want %q", network, err, want)
		}
	}
}

func TestTheCLIHasNoTokenReaderForANetworkItCannotRead(t *testing.T) {
	t.Parallel()
	for _, network := range []uuid.UUID{chainids.GetXRPLBlockchainID(models.XRPLTestnet), uuid.New()} {
		if err := openReader(t, network); !errors.Is(err, ErrNoTokenReader) || !strings.Contains(err.Error(), network.String()) {
			t.Errorf("reader of %s: %v, want ErrNoTokenReader naming it", network, err)
		}
	}
}
