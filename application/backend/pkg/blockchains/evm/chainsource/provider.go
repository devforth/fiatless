package chainsource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"
)

// maxCatalogResponseBytes bounds one chain-catalog response.
const maxCatalogResponseBytes = 32 << 20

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

type ChainProvider interface {
	GetAvailableChains(ctx context.Context) ([]EVMChain, error)
}

type ChainIDNetworkProvider struct {
	cache      []EVMChain
	lastUpdate time.Time
	mu         sync.RWMutex
}

func NewChainIDNetworkProvider() *ChainIDNetworkProvider {
	return &ChainIDNetworkProvider{}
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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chainid.network/chains.json", nil)
	if err != nil {
		return nil, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	// Bounded: this is a third-party chain catalog, so an endless body is a
	// remote party's decision rather than this deployment's.
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogResponseBytes))
	if err != nil {
		return nil, err
	}

	var rawChains []struct {
		Name           string `json:"name"`
		Chain          string `json:"chain"`
		ChainID        int64  `json:"chainId"`
		NativeCurrency struct {
			Name     string `json:"name"`
			Symbol   string `json:"symbol"`
			Decimals int    `json:"decimals"`
		} `json:"nativeCurrency"`
		Slip44    uint32   `json:"slip44"`
		RPC       []string `json:"rpc"`
		Explorers []struct {
			URL string `json:"url"`
		} `json:"explorers"`
	}

	if err := json.Unmarshal(bodyBytes, &rawChains); err != nil {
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
