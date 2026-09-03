package etherscan

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const erc20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

var ErrProxyResultNotFound = errors.New("etherscan: proxy result not found")

// HTTPStatusError preserves retry classification without retaining a provider
// response body (which can contain request or account details).
type HTTPStatusError struct {
	Action     string
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return "etherscan: unexpected HTTP status"
	}
	return fmt.Sprintf("etherscan %s: HTTP %d", e.Action, e.StatusCode)
}

// HTTPStatusCode lets the history classifier read the status without
// importing this package.
func (e *HTTPStatusError) HTTPStatusCode() int { return e.StatusCode }

// TransferLog is the canonical identity supplied by Etherscan's logs API.
// Numeric fields are hex quantities, exactly as returned by JSON-RPC-style
// log endpoints.
type TransferLog struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	BlockHash        string   `json:"blockHash"`
	TimeStamp        string   `json:"timeStamp"`
	LogIndex         string   `json:"logIndex"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
}

// ProxyTransaction contains the parent transaction metadata needed to make
// token-log and internal-trace observations converge with node parsing.
type ProxyTransaction struct {
	Hash             string  `json:"hash"`
	BlockHash        string  `json:"blockHash"`
	BlockNumber      string  `json:"blockNumber"`
	TransactionIndex string  `json:"transactionIndex"`
	From             string  `json:"from"`
	To               *string `json:"to"`
	Value            string  `json:"value"`
	GasPrice         string  `json:"gasPrice"`
	Input            string  `json:"input"`
}

type ReceiptLog struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	BlockHash        string   `json:"blockHash"`
	LogIndex         string   `json:"logIndex"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	Removed          bool     `json:"removed"`
}

// TransactionReceipt includes optional rollup/blob fee components. The
// adapter treats malformed or incomplete fee data as a permanent provider
// incompatibility instead of estimating money.
type TransactionReceipt struct {
	TransactionHash   string       `json:"transactionHash"`
	BlockHash         string       `json:"blockHash"`
	BlockNumber       string       `json:"blockNumber"`
	TransactionIndex  string       `json:"transactionIndex"`
	From              string       `json:"from"`
	To                *string      `json:"to"`
	Status            string       `json:"status"`
	GasUsed           string       `json:"gasUsed"`
	EffectiveGasPrice string       `json:"effectiveGasPrice"`
	BlobGasUsed       string       `json:"blobGasUsed"`
	BlobGasPrice      string       `json:"blobGasPrice"`
	L1Fee             string       `json:"l1Fee"`
	Logs              []ReceiptLog `json:"logs"`
}

// ListERC20TransferLogs returns one direction of Transfer logs for a wallet.
// outgoing selects topic1 (from); false selects topic2 (to). Calling both and
// deduplicating by transaction hash plus log index covers self-transfers
// without inventing the log index omitted by the account tokentx endpoint.
func (c *Client) ListERC20TransferLogs(
	ctx context.Context,
	chainID int64,
	contract string,
	wallet string,
	outgoing bool,
	startBlock int64,
	endBlock int64,
	page int,
	offset int,
) ([]TransferLog, error) {
	topicAddress, err := indexedAddressTopic(wallet)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"chainid":   {strconv.FormatInt(chainID, 10)},
		"module":    {"logs"},
		"action":    {"getLogs"},
		"address":   {contract},
		"fromBlock": {strconv.FormatInt(startBlock, 10)},
		"toBlock":   {strconv.FormatInt(endBlock, 10)},
		"page":      {strconv.Itoa(page)},
		"offset":    {strconv.Itoa(offset)},
		"topic0":    {erc20TransferTopic},
		"apikey":    {c.apiKey},
	}
	if outgoing {
		q.Set("topic1", topicAddress)
		q.Set("topic0_1_opr", "and")
	} else {
		q.Set("topic2", topicAddress)
		q.Set("topic0_2_opr", "and")
	}

	body, err := c.get(ctx, "getLogs", q)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("etherscan getLogs: malformed response: %w", err)
	}
	if envelope.Status != "1" {
		if strings.EqualFold(strings.TrimSpace(envelope.Message), "No records found") ||
			strings.EqualFold(strings.TrimSpace(envelope.Message), "No transactions found") {
			return nil, nil
		}
		var detail string
		_ = json.Unmarshal(envelope.Result, &detail)
		return nil, classifyError("getLogs", envelope.Message, detail)
	}
	var logs []TransferLog
	if err := json.Unmarshal(envelope.Result, &logs); err != nil {
		return nil, fmt.Errorf("etherscan getLogs: malformed result: %w", err)
	}
	return logs, nil
}

func (c *Client) GetTransactionByHash(ctx context.Context, chainID int64, txHash string) (ProxyTransaction, error) {
	var transaction ProxyTransaction
	if err := c.proxy(ctx, chainID, "eth_getTransactionByHash", txHash, &transaction); err != nil {
		return ProxyTransaction{}, err
	}
	return transaction, nil
}

func (c *Client) GetTransactionReceipt(ctx context.Context, chainID int64, txHash string) (TransactionReceipt, error) {
	var receipt TransactionReceipt
	if err := c.proxy(ctx, chainID, "eth_getTransactionReceipt", txHash, &receipt); err != nil {
		return TransactionReceipt{}, err
	}
	return receipt, nil
}

func (c *Client) proxy(ctx context.Context, chainID int64, action, txHash string, target any) error {
	q := url.Values{
		"chainid": {strconv.FormatInt(chainID, 10)},
		"module":  {"proxy"},
		"action":  {action},
		"txhash":  {txHash},
		"apikey":  {c.apiKey},
	}
	body, err := c.get(ctx, action, q)
	if err != nil {
		return err
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("etherscan %s: malformed response: %w", action, err)
	}
	if envelope.Error != nil {
		return fmt.Errorf("etherscan %s proxy error %d", action, envelope.Error.Code)
	}
	trimmed := strings.TrimSpace(string(envelope.Result))
	if trimmed == "" || trimmed == "null" {
		return fmt.Errorf("%w (%s)", ErrProxyResultNotFound, action)
	}
	if err := json.Unmarshal(envelope.Result, target); err != nil {
		return fmt.Errorf("etherscan %s: malformed result: %w", action, err)
	}
	return nil
}

func (c *Client) get(ctx context.Context, action string, q url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, redactedTransportError(action, "build request", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, redactedTransportError(action, "transport request", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{Action: action, StatusCode: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("etherscan %s: read response: %w", action, err)
	}
	return body, nil
}

func indexedAddressTopic(address string) (string, error) {
	if len(address) != 42 || !strings.HasPrefix(address, "0x") {
		return "", errors.New("etherscan logs: wallet must be a 20-byte 0x-prefixed address")
	}
	decoded, err := hex.DecodeString(address[2:])
	if err != nil || len(decoded) != 20 {
		return "", errors.New("etherscan logs: wallet must be a 20-byte 0x-prefixed address")
	}
	return "0x" + strings.Repeat("0", 24) + strings.ToLower(address[2:]), nil
}
