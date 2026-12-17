package chainsource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

func catalogAt(t *testing.T, body string) ([]EVMChain, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	return (&ChainIDNetworkProvider{url: server.URL}).GetAvailableChains(context.Background())
}

// Two networks as chainid.network lists them, one leaving out its explorers and one with null RPCs.
func TestTheCatalogReadsAsTheNetworksItLists(t *testing.T) {
	chains, err := catalogAt(t, `[
		{"name":"Ethereum Mainnet","chain":"ETH","chainId":1,"nativeCurrency":{"name":"Ether","symbol":"ETH","decimals":18},
		 "slip44":60,"rpc":["https://mainnet.infura.io/v3/${INFURA_API_KEY}","https://eth.llamarpc.com"],
		 "explorers":[{"name":"etherscan","url":"https://etherscan.io","standard":"EIP3091"}]},
		{"name":"Sepolia","chain":"ETH","chainId":11155111,"rpc":null,
		 "nativeCurrency":{"name":"Sepolia Ether","symbol":"ETH","decimals":18}}]`)
	want := []EVMChain{
		{Name: "Ethereum Mainnet", Chain: "ETH", ChainID: 1, Slip44: 60,
			NativeCurrency: NativeCurrency{Name: "Ether", Symbol: "ETH", Decimals: 18},
			RPCs: []EVMRPC{{URL: "https://mainnet.infura.io/v3/${INFURA_API_KEY}", Variables: []string{"INFURA_API_KEY"}},
				{URL: "https://eth.llamarpc.com"}},
			Explorers: []string{"https://etherscan.io"}},
		{Name: "Sepolia", Chain: "ETH", ChainID: 11155111,
			NativeCurrency: NativeCurrency{Name: "Sepolia Ether", Symbol: "ETH", Decimals: 18}},
	}
	if err != nil || !reflect.DeepEqual(chains, want) {
		t.Fatalf("the catalog read as %+v, %v", chains, err)
	}
}

// Past 8 MiB, 20,000 networks, or a network past 1,000 RPCs or explorers, the catalog is refused before the rest
// decode, however small its rows.
func TestACatalogPastWhatChainidNetworkListsIsRefused(t *testing.T) {
	list := func(count int, row string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(row+",", count), ",") + "]"
	}
	named := `{"name":"` + strings.Repeat("n", 1000) + `"}`
	for _, test := range []struct {
		name, body string
		chains     int
		refused    error
	}{
		{"20,000 networks", list(20_000, "{}"), 20_000, nil},
		{"20,001 networks", list(20_001, "{}"), 0, httpclient.ErrTooManyRows},
		{"1,000 RPCs", `[{"rpc":` + list(1_000, `""`) + `}]`, 1, nil},
		{"1,001 RPCs", `[{"rpc":` + list(1_001, `""`) + `}]`, 0, httpclient.ErrTooManyRows},
		{"1,000 explorers", `[{"explorers":` + list(1_000, "{}") + `}]`, 1, nil},
		{"1,001 explorers", `[{"explorers":` + list(1_001, "{}") + `}]`, 0, httpclient.ErrTooManyRows},
		{"8,000 networks of 1 KB", list(8_000, named), 8_000, nil},
		{"9,000 networks of 1 KB", list(9_000, named), 0, httpclient.ErrResponseTooLarge},
	} {
		chains, err := catalogAt(t, test.body)
		if !errors.Is(err, test.refused) || len(chains) != test.chains {
			t.Errorf("%s read as %d networks, %v", test.name, len(chains), err)
		}
	}
}
