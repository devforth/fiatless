package client

import (
	"context"
	"errors"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/contract"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"
	"fiatless/pkg/httpclient"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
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

// if rps > 0, the client will be rate limited
func NewEthereumClient(url string, rps float64) (*EthereumClient, error) {
	rateTransport := httpclient.NewRateLimitedTransport(rps, nil)
	rpcClient, err := rpc.DialOptions(context.Background(), url, rpc.WithHTTPClient(&http.Client{Transport: rateTransport}))

	if err != nil {
		return nil, &RPCTransportError{cause: err}
	}
	// Create ethclient
	ethClient := ethclient.NewClient(rpcClient)

	return &EthereumClient{
		rpcClient:     rpcClient,
		ethClient:     ethClient,
		rateTransport: rateTransport,
	}, nil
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

func (c *EthereumClient) GetBlocksRange(ctx context.Context, startBlock, endBlock *big.Int) ([]*types.Block, error) {
	if startBlock == nil || endBlock == nil {
		return nil, fmt.Errorf("startBlock and endBlock must be non-nil")
	}
	if endBlock.Cmp(startBlock) < 0 {
		return nil, fmt.Errorf("endBlock must be >= startBlock")
	}

	diff := new(big.Int).Sub(endBlock, startBlock)
	diff.Add(diff, big.NewInt(1))
	if !diff.IsInt64() {
		return nil, fmt.Errorf("block range too large")
	}
	total := int(diff.Int64())
	if total <= 0 {
		return nil, fmt.Errorf("invalid block range")
	}

	const chunkSize = 100

	const maxTotal = 100000
	if total > maxTotal {
		return nil, fmt.Errorf("requested range too large: %d blocks (max %d)", total, maxTotal)
	}

	results := make([]*types.Block, total)

	// Process range in chunks
	for offset := 0; offset < total; offset += chunkSize {
		endOffset := int(math.Min(float64(offset+chunkSize), float64(total)))
		chunkLen := endOffset - offset

		batch := make([]rpc.BatchElem, chunkLen)
		for i := range batch {
			blockNum := new(big.Int).Add(startBlock, big.NewInt(int64(offset+i)))
			batch[i] = rpc.BatchElem{
				Method: "eth_getBlockByNumber",
				Args:   []any{fmt.Sprintf("0x%x", blockNum), true},
				Result: new(types.Block),
			}
		}

		// Execute batch
		if err := c.rpcClient.BatchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("batch call failed for chunk starting at %d: %w", offset, err)
		}

		// Unpack results into the global slice, preserving order (nil on error)
		for i, elem := range batch {
			idx := offset + i
			if elem.Error != nil {
				results[idx] = nil
				continue
			}
			blk, ok := elem.Result.(*types.Block)
			if !ok || blk == nil {
				results[idx] = nil
				continue
			}
			results[idx] = blk
		}
	}

	return results, nil
}

func (c *EthereumClient) GetReceiptsByTxHashes(ctx context.Context, txHashes []common.Hash) ([]*types.Receipt, error) {
	// Quick return for empty input
	n := len(txHashes)
	if n == 0 {
		return []*types.Receipt{}, nil
	}

	const chunkSize = 100
	const maxTotal = 100000
	if n > maxTotal {
		return nil, fmt.Errorf("requested receipts too many: %d (max %d)", n, maxTotal)
	}

	results := make([]*types.Receipt, n)

	// helper min using math.Min for readability
	min := func(a, b int) int {
		if a < b {
			return a
		}
		return b
	}

	for offset := 0; offset < n; offset += chunkSize {
		end := min(offset+chunkSize, n)
		chunkLen := end - offset

		batch := make([]rpc.BatchElem, chunkLen)
		for i := range batch {
			idx := offset + i
			batch[i] = rpc.BatchElem{
				Method: "eth_getTransactionReceipt",
				Args:   []any{txHashes[idx].Hex()},
				Result: new(types.Receipt),
			}
		}

		if err := c.rpcClient.BatchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("batch call failed for receipts chunk starting at %d: %w", offset, err)
		}

		for i, elem := range batch {
			target := offset + i
			if elem.Error != nil {
				results[target] = nil
				continue
			}
			rcpt, ok := elem.Result.(*types.Receipt)
			if !ok || rcpt == nil {
				results[target] = nil
				continue
			}
			results[target] = rcpt
		}
	}

	return results, nil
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

func (c *EthereumClient) Withdraw(ctx context.Context, wallet withdrawal.TransactionSigner, toAddress address.EthereumAddress, amount *decimal.Decimal, tokenAddress *address.EthereumAddress, chainID *big.Int) (models.EthereumWithdrawResponse, error) {
	var tx *types.Transaction
	processor := withdrawal.NewWithdrawalProcessor(c.ethClient, wallet, chainID)
	var transferErr error

	if tokenAddress != nil {
		contract, err := contract.NewERC20Contract(c.ethClient, *tokenAddress)
		if err != nil {
			return models.EthereumWithdrawResponse{}, fmt.Errorf("failed to create contract: %w", err)
		}
		tx, transferErr = processor.TransferToken(ctx, contract, common.HexToAddress(toAddress.String()), amount)
	} else {
		tx, transferErr = processor.TransferETH(ctx, common.HexToAddress(toAddress.String()), amount)
	}

	if transferErr != nil {
		return models.EthereumWithdrawResponse{}, fmt.Errorf("failed to transfer: %w", transferErr)
	}

	return models.EthereumWithdrawResponse{
		TransactionID: tx.Hash().Hex(),
	}, nil
}

// SweepNative sends the entire native balance (minus the network fee) to
// toAddress. It exists because a normal Withdraw of the full balance can never
// succeed: the fee is charged on top of the amount.
func (c *EthereumClient) SweepNative(ctx context.Context, wallet withdrawal.TransactionSigner, toAddress address.EthereumAddress, chainID *big.Int) (models.EthereumWithdrawResponse, error) {
	processor := withdrawal.NewWithdrawalProcessor(c.ethClient, wallet, chainID)
	tx, err := processor.TransferETHMax(ctx, common.HexToAddress(toAddress.String()))
	if err != nil {
		return models.EthereumWithdrawResponse{}, fmt.Errorf("failed to sweep native balance: %w", err)
	}
	return models.EthereumWithdrawResponse{TransactionID: tx.Hash().Hex()}, nil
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

func (c *EthereumClient) GetLogs(ctx context.Context, startBlock big.Int, endBlock *big.Int) ([]types.Log, error) {
	filter := ethereum.FilterQuery{
		FromBlock: &startBlock,
		ToBlock:   endBlock,
	}

	logs, err := c.ethClient.FilterLogs(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to get logs: %w", err)
	}

	return logs, nil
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
