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
	// go-ethereum's Close does nothing over HTTP, so Close drops the keep-alive connections here.
	transport *http.Transport
	// The client go-ethereum was handed, for calls read as they arrive.
	http *http.Client
}

// Error() never shows the endpoint: provider URLs often carry credentials.
type RPCTransportError struct {
	cause error
}

var ErrInvalidRestrictedRPCEndpoint = errors.New("ethereum restricted RPC endpoint is invalid")

// What errors print for the node: the real URL may carry a provider key, and a plausible-looking one reads as wrong.
const withheldEndpoint = "http://node-url-withheld.invalid"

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

// The status without endpoint or body, so a caller can tell a refused method (403/404/405) from a failed request.
func (e *restrictedRPCStatusError) HTTPStatusCode() int {
	return e.statusCode
}

// go-ethereum only sees a placeholder URL; the real endpoint lives here, below net/http's error formatting.
type restrictedRPCEndpointTransport struct {
	endpoint *url.URL
	base     http.RoundTripper
	// MaxAnswerBytes; a test lowers it.
	maxAnswer int64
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
	if !httpclient.Streamed(req.Context()) {
		response.Body = httpclient.Ceiling(response.Body, t.maxAnswer)
	}
	return response, nil
}

// go-ethereum holds an answer whole, read before any check. A block's receipts at a 120M gas limit, all of them the
// cheapest logs, run to some 110 MB; StreamCall's answers (traces) are read a value at a time and never meet this.
const MaxAnswerBytes = 256 << 20

func (e *RPCTransportError) Error() string { return "ethereum RPC transport initialization failed" }
func (e *RPCTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// HTTP only: a WebSocket dialer would bypass the resolved-IP guard.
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
			endpoint:  parsed,
			base:      rateTransport,
			maxAnswer: MaxAnswerBytes,
		},
		CheckRedirect: httpclient.RefuseRedirect,
	}
	// Only restrictedRPCEndpointTransport holds the real URL, so outer errors format this inert placeholder.
	rpcClient, err := rpc.DialOptions(
		context.Background(), withheldEndpoint, rpc.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, &RPCTransportError{cause: err}
	}
	return &EthereumClient{
		rpcClient:     rpcClient,
		ethClient:     ethclient.NewClient(rpcClient),
		rateTransport: rateTransport,
		transport:     restrictedTransport,
		http:          httpClient,
	}, nil
}

func (c *EthereumClient) BlockNumber(ctx context.Context) (uint64, error) {
	return c.ethClient.BlockNumber(ctx)
}

func (c *EthereumClient) Client() *ethclient.Client {
	return c.ethClient
}

func (c *EthereumClient) GetBalance(ctx context.Context, address address.EthereumAddress, includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error) {
	result := models.EthereumWalletBalance{}

	if includeETH {
		balance, err := c.ethClient.BalanceAt(ctx, address, nil)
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

func (c *EthereumClient) Close() {
	if c.rpcClient != nil {
		c.rpcClient.Close()
	}
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

func (c *EthereumClient) UpdateRateLimit(rps float64) {
	c.rateTransport.UpdateRPS(rps)
}
