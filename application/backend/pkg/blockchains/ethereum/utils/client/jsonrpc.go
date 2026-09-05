package client

import (
	"context"
	"errors"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/contract"
	"fiatless/pkg/httpclient"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

type EthereumClient struct {
	rpcClient     *rpc.Client
	ethClient     *ethclient.Client
	rateTransport *httpclient.RateLimitedTransport
}

// RPCTransportError preserves the underlying error for errors.Is/errors.As but
// keeps Error() free of the configured endpoint. Provider URLs frequently
// contain credential-bearing paths or query parameters.
type RPCTransportError struct {
	cause error
}

var ErrInvalidRestrictedRPCEndpoint = errors.New("ethereum restricted RPC endpoint is invalid")

// RPCRuntimeTransportError is the shared redaction boundary for every method
// using a restricted dynamic RPC endpoint. The underlying error remains
// available to errors.Is/errors.As, while ordinary logs never receive the
// credential-bearing endpoint or provider response body.
type RPCRuntimeTransportError struct {
	cause error
}

func (e *RPCRuntimeTransportError) Error() string {
	return "ethereum restricted RPC request failed"
}

func (e *RPCRuntimeTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type restrictedRPCStatusError struct {
	statusCode int
}

func (e *restrictedRPCStatusError) Error() string {
	return "ethereum restricted RPC returned a non-success HTTP status"
}

// HTTPStatusCode exposes the status without the endpoint or body, so a
// caller can tell a method the provider refuses outright (403/404/405) from
// a request that failed. The canonical source reads it through errors.As.
func (e *restrictedRPCStatusError) HTTPStatusCode() int {
	return e.statusCode
}

// restrictedRPCEndpointTransport keeps the real endpoint below net/http's
// public error boundary. go-ethereum builds requests against a credential-free
// placeholder, this transport clones and rewrites them only for the validated
// dial, and every transport/status error is replaced before returning upward.
type restrictedRPCEndpointTransport struct {
	endpoint *url.URL
	base     http.RoundTripper
}

func (t *restrictedRPCEndpointTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.endpoint == nil || t.base == nil || req == nil {
		return nil, &RPCRuntimeTransportError{cause: ErrInvalidRestrictedRPCEndpoint}
	}
	request := req.Clone(req.Context())
	endpoint := *t.endpoint
	request.URL = &endpoint
	request.Host = endpoint.Host
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, &RPCRuntimeTransportError{cause: err}
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if response.Body != nil {
			_ = response.Body.Close()
		}
		if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
			return nil, &RPCRuntimeTransportError{cause: httpclient.ErrRedirectRefused}
		}
		return nil, &RPCRuntimeTransportError{cause: &restrictedRPCStatusError{statusCode: response.StatusCode}}
	}
	return response, nil
}

func (e *RPCTransportError) Error() string { return "ethereum RPC transport initialization failed" }
func (e *RPCTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NewRestrictedEthereumClient keeps the real endpoint below the public error
// boundary while enforcing a connection-time DNS policy, disabling environment
// proxies, and refusing all redirects. Dynamic profiles normally disallow
// private addresses; deployment-owned built-ins may pass an explicit private
// endpoint allowance. WebSocket endpoints are deliberately unsupported because
// this HTTP transport cannot apply its resolved-IP guarantee to a WS dialer.
func NewRestrictedEthereumClient(rawURL string, rps float64, allowPrivate bool) (*EthereumClient, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, &RPCTransportError{cause: ErrInvalidRestrictedRPCEndpoint}
	}
	restrictedTransport := httpclient.NewRestrictedTransport(allowPrivate)
	rateTransport := httpclient.NewRateLimitedTransport(rps, restrictedTransport)
	httpClient := &http.Client{
		Transport: &restrictedRPCEndpointTransport{
			endpoint: parsed,
			base:     rateTransport,
		},
		CheckRedirect: httpclient.RefuseRedirect,
	}
	// The real URL is held only by restrictedRPCEndpointTransport. net/http and
	// go-ethereum therefore format all outer errors with this inert placeholder.
	rpcClient, err := rpc.DialOptions(
		context.Background(), "http://restricted-rpc.invalid", rpc.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, &RPCTransportError{cause: err}
	}
	return &EthereumClient{
		rpcClient:     rpcClient,
		ethClient:     ethclient.NewClient(rpcClient),
		rateTransport: rateTransport,
	}, nil
}

func (c *EthereumClient) BlockNumber(ctx context.Context) (uint64, error) {
	return c.ethClient.BlockNumber(ctx)
}

// Client returns the underlying ethclient for direct use
func (c *EthereumClient) Client() *ethclient.Client {
	return c.ethClient
}

func (c *EthereumClient) GetBalance(ctx context.Context, address address.EthereumAddress, includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error) {
	result := models.EthereumWalletBalance{}

	if includeETH {
		balance, err := c.ethClient.BalanceAt(ctx, address, nil) // nil for latest block
		if err != nil {
			return models.EthereumWalletBalance{}, fmt.Errorf("failed to get ETH balance: %w", err)
		}
		result.ETHBalance = decimal.NewFromBigInt(balance, -18)
	}

	for _, tokenAddr := range erc20Tokens {
		tokenBalance, err := c.getERC20Balance(ctx, address, tokenAddr)
		if err != nil {
			return models.EthereumWalletBalance{}, fmt.Errorf("failed to get token balance for %s: %w", tokenAddr, err)
		}
		tokenBalanceDecimal, err := c.GetDecimals(ctx, tokenAddr)
		if err != nil {
			return models.EthereumWalletBalance{}, fmt.Errorf("failed to get decimals: %w", err)
		}
		balanceDecimal := decimal.NewFromBigInt(&tokenBalance, -int32(tokenBalanceDecimal))

		result.ERC20Balances = append(result.ERC20Balances, models.ERC20Balance{
			ContractAddress: tokenAddr,
			Balance:         balanceDecimal,
		})
	}

	return result, nil
}

// getERC20Balance gets the balance of an ERC20 token for a specific address
func (c *EthereumClient) getERC20Balance(ctx context.Context, address address.EthereumAddress, tokenAddress address.EthereumAddress) (big.Int, error) {
	contract, err := contract.NewERC20Contract(c.ethClient, tokenAddress)
	if err != nil {
		return *big.NewInt(0), fmt.Errorf("failed to create contract: %w", err)
	}

	balanceOf, err := contract.Functions.Get("balanceOf")
	if err != nil {
		return *big.NewInt(0), fmt.Errorf("failed to get balanceOf function: %w", err)
	}

	result, err := balanceOf.Call(ctx, address)
	if err != nil {
		return *big.NewInt(0), err
	}

	if len(result) == 0 {
		return *big.NewInt(0), fmt.Errorf("balanceOf returned no data")
	}
	balance, ok := result[0].(*big.Int)
	if !ok || balance == nil {
		return *big.NewInt(0), fmt.Errorf("unexpected balance type %T", result[0])
	}

	return *balance, nil
}

func (c *EthereumClient) GetDecimals(ctx context.Context, tokenAddress address.EthereumAddress) (uint8, error) {
	contract, err := contract.NewERC20Contract(c.ethClient, tokenAddress)
	if err != nil {
		return 0, fmt.Errorf("failed to create contract: %w", err)
	}

	decimals, err := contract.Functions.Get("decimals")
	if err != nil {
		return 0, fmt.Errorf("failed to get decimals: %w", err)
	}

	decimalsResult, err := decimals.Call(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get decimals: %w", err)
	}

	if len(decimalsResult) == 0 {
		return 0, fmt.Errorf("decimals returned no data")
	}
	decimalsValue, ok := decimalsResult[0].(uint8)
	if !ok {
		return 0, fmt.Errorf("unexpected decimals type %T", decimalsResult[0])
	}
	return decimalsValue, nil
}

// Close closes the RPC client connection
func (c *EthereumClient) Close() {
	if c.rpcClient != nil {
		c.rpcClient.Close()
	}
}

func (c *EthereumClient) UpdateRateLimit(rps float64) {
	c.rateTransport.UpdateRPS(rps)
}
