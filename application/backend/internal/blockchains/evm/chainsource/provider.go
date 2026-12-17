package chainsource

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// chainid.network lists about 3,000 networks in 1.3 MB, of at most tens of RPCs and explorers each: past these an answer
// is refused before the rest decode, since a body of empty values decodes into some forty times its size.
const (
	maxCatalogResponseBytes = 8 << 20
	maxCatalogChains        = 20_000
	maxCatalogEntries       = 1_000
)

// A network's list, refused past maxCatalogEntries before the rest decode.
type catalogList[T any] []T

func (list *catalogList[T]) UnmarshalJSON(data []byte) error {
	// As a plain slice decodes null.
	if string(data) == "null" {
		*list = nil
		return nil
	}
	rows, err := httpclient.DecodeRows[T](data, maxCatalogEntries)
	*list = rows
	return err
}

type catalogChain struct {
	Name           string `json:"name"`
	Chain          string `json:"chain"`
	ChainID        int64  `json:"chainId"`
	NativeCurrency struct {
		Name     string `json:"name"`
		Symbol   string `json:"symbol"`
		Decimals int    `json:"decimals"`
	} `json:"nativeCurrency"`
	Slip44    uint32              `json:"slip44"`
	RPC       catalogList[string] `json:"rpc"`
	Explorers catalogList[struct {
		URL string `json:"url"`
	}] `json:"explorers"`
}

type EVMRPC struct {
	URL       string   `json:"url"`
	Variables []string `json:"variables"`
}

type NativeCurrency struct {
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	Decimals int    `json:"decimals"`
}

type EVMChain struct {
	Name           string         `json:"name"`
	Chain          string         `json:"chain"`
	ChainID        int64          `json:"chain_id"`
	NativeCurrency NativeCurrency `json:"native_currency"`
	Slip44         uint32         `json:"slip44"`
	RPCs           []EVMRPC       `json:"rpcs"`
	Explorers      []string       `json:"explorers"`
}

type ChainIDNetworkProvider struct {
	url        string
	cache      []EVMChain
	lastUpdate time.Time
	mu         sync.RWMutex
}

func NewChainIDNetworkProvider() *ChainIDNetworkProvider {
	return &ChainIDNetworkProvider{url: "https://chainid.network/chains.json"}
}

func (p *ChainIDNetworkProvider) GetAvailableChains(ctx context.Context) ([]EVMChain, error) {
	p.mu.RLock()
	if !p.lastUpdate.IsZero() && time.Since(p.lastUpdate) < time.Hour {
		defer p.mu.RUnlock()
		return p.cache, nil
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.lastUpdate.IsZero() && time.Since(p.lastUpdate) < time.Hour {
		return p.cache, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := httpclient.Do(&http.Client{Transport: httpclient.DefaultTransport}, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	bodyBytes, err := httpclient.ReadBody(resp.Body, maxCatalogResponseBytes)
	if err != nil {
		return nil, err
	}

	rawChains, err := httpclient.DecodeRows[catalogChain](bodyBytes, maxCatalogChains)
	if err != nil {
		return nil, err
	}

	var chains []EVMChain
	variableRegex := regexp.MustCompile(`\$\{(.*?)\}`)

	for _, raw := range rawChains {
		var rpcs []EVMRPC
		for _, rpcURL := range raw.RPC {
			matches := variableRegex.FindAllStringSubmatch(rpcURL, -1)
			var variables []string
			for _, match := range matches {
				if len(match) > 1 {
					variables = append(variables, match[1])
				}
			}
			rpcs = append(rpcs, EVMRPC{
				URL:       rpcURL,
				Variables: variables,
			})
		}

		var explorers []string
		for _, e := range raw.Explorers {
			explorers = append(explorers, e.URL)
		}

		chains = append(chains, EVMChain{
			Name:    raw.Name,
			Chain:   raw.Chain,
			ChainID: raw.ChainID,
			NativeCurrency: NativeCurrency{
				Name:     raw.NativeCurrency.Name,
				Symbol:   raw.NativeCurrency.Symbol,
				Decimals: raw.NativeCurrency.Decimals,
			},
			Slip44:    raw.Slip44,
			RPCs:      rpcs,
			Explorers: explorers,
		})
	}

	p.cache = chains
	p.lastUpdate = time.Now()

	return chains, nil
}
