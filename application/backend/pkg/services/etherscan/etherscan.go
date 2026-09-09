// Package etherscan is a thin client for the Etherscan V2 multichain API;
// every request carries an explicit chainid, so one client serves every EVM
// chain. Transport concerns only: rate limiting, typed errors, decoding.
package etherscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fiatless/pkg/httpclient"
)

const DefaultBaseURL = "https://api.etherscan.io/v2/api"

// Typed provider errors: a bad key, a rate limit and an unserved chain are
// distinguishable from a transient failure.
var (
	ErrRateLimited      = errors.New("etherscan: rate limited")
	ErrInvalidAPIKey    = errors.New("etherscan: invalid api key")
	ErrUnsupportedChain = errors.New("etherscan: unsupported chain id")
)

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// NewClient builds a V2 client. baseURL "" means the public endpoint; rps <= 0
// disables client-side rate limiting; base nil uses http.DefaultTransport.
func NewClient(baseURL, apiKey string, rps float64, base http.RoundTripper) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		http: &http.Client{
			Timeout:       30 * time.Second,
			Transport:     httpclient.NewRateLimitedTransport(rps, base),
			CheckRedirect: httpclient.RefuseRedirect,
		},
	}
}

// Transaction is one row of txlist, txlistinternal or tokentx. Etherscan
// serves every field as a string; fields a given action does not include
// simply decode empty.
type Transaction struct {
	BlockNumber     string `json:"blockNumber"`
	TimeStamp       string `json:"timeStamp"`
	Hash            string `json:"hash"`
	From            string `json:"from"`
	To              string `json:"to"`
	Value           string `json:"value"`
	Gas             string `json:"gas"`
	GasUsed         string `json:"gasUsed"`
	GasPrice        string `json:"gasPrice"`
	IsError         string `json:"isError"`
	TxReceiptStatus string `json:"txreceipt_status"`
	Input           string `json:"input"`
	ContractAddress string `json:"contractAddress"`
	TokenDecimal    string `json:"tokenDecimal"`
	Type            string `json:"type"`
	TraceID         string `json:"traceId"`
	ErrCode         string `json:"errCode"`
}

// ListNormalTransactions returns the address's external transactions in
// [startBlock, endBlock], oldest first.
func (c *Client) ListNormalTransactions(ctx context.Context, chainID int64, address string, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	return c.list(ctx, chainID, "txlist", url.Values{"address": {address}}, startBlock, endBlock, page, offset)
}

// ListInternalTransactionsByBlockRange returns every internal transfer in the
// block range regardless of address; page/offset <= 0 lets Etherscan apply
// its defaults.
func (c *Client) ListInternalTransactionsByBlockRange(ctx context.Context, chainID int64, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	return c.list(ctx, chainID, "txlistinternal", nil, startBlock, endBlock, page, offset)
}

// ListTokenTransfers returns the address's ERC20/BEP20 transfer events for one
// token contract in [startBlock, endBlock], oldest first.
func (c *Client) ListTokenTransfers(ctx context.Context, chainID int64, address, contract string, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	return c.list(ctx, chainID, "tokentx", url.Values{"address": {address}, "contractaddress": {contract}}, startBlock, endBlock, page, offset)
}

func (c *Client) list(ctx context.Context, chainID int64, action string, extra url.Values, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	q := url.Values{
		"chainid":    {strconv.FormatInt(chainID, 10)},
		"module":     {"account"},
		"action":     {action},
		"startblock": {strconv.FormatInt(startBlock, 10)},
		"endblock":   {strconv.FormatInt(endBlock, 10)},
		"sort":       {"asc"},
		"apikey":     {c.apiKey},
	}
	if page > 0 && offset > 0 {
		q.Set("page", strconv.Itoa(page))
		q.Set("offset", strconv.Itoa(offset))
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Set(k, v)
		}
	}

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
		return nil, fmt.Errorf("etherscan %s: HTTP %s", action, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("etherscan %s: read response: %w", action, err)
	}

	var envelope response
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("etherscan %s: malformed response: %w", action, err)
	}

	if envelope.Status != "1" {
		// "No transactions found" is an empty result, not a failure.
		if strings.EqualFold(strings.TrimSpace(envelope.Message), "No transactions found") {
			return nil, nil
		}
		return nil, notOKError(action, envelope.Message, envelope.Result)
	}

	var rows []Transaction
	if err := json.Unmarshal(envelope.Result, &rows); err != nil {
		return nil, fmt.Errorf("etherscan %s: malformed result: %w", action, err)
	}
	return rows, nil
}

// response is the shape every Etherscan endpoint answers in. The module=account
// endpoints report failure through status/message; module=proxy reports it
// through the JSON-RPC-style error object; coverage's block lookup can see
// either. Absent fields simply stay zero, so one struct decodes all of them.
type response struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// notOKError maps a NOTOK envelope onto the typed errors. A detail that fails
// to decode is joined to the provider error rather than dropped; an absent
// result is not a decode failure. The API key never appears in these messages.
func notOKError(action, message string, result json.RawMessage) error {
	var detail string
	var decodeErr error
	if len(result) > 0 {
		decodeErr = json.Unmarshal(result, &detail)
	}
	classified := classifyError(action, message, detail)
	if decodeErr != nil {
		return errors.Join(classified, fmt.Errorf("etherscan %s: decode NOTOK result: %w", action, decodeErr))
	}
	return classified
}

func classifyError(action, message, detail string) error {
	lowered := strings.ToLower(detail + " " + message)
	switch {
	case strings.Contains(lowered, "rate limit"):
		return fmt.Errorf("%w (%s)", ErrRateLimited, action)
	case strings.Contains(lowered, "invalid api key"), strings.Contains(lowered, "missing/invalid api key"):
		return fmt.Errorf("%w (%s)", ErrInvalidAPIKey, action)
	case strings.Contains(lowered, "unsupported chain"), strings.Contains(lowered, "invalid chainid"), strings.Contains(lowered, "missing or unsupported chainid"):
		return fmt.Errorf("%w (%s)", ErrUnsupportedChain, action)
	default:
		return fmt.Errorf("etherscan %s failed: message=%q result=%q", action, message, detail)
	}
}
