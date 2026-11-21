// Package etherscan is an Etherscan V2 client; every request carries chainid, so one client serves every EVM chain.
package etherscan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fiatless/pkg/httpclient"
)

const DefaultBaseURL = "https://api.etherscan.io/v2/api"

// A txlist row carries its call data, which no ceiling bounds: past this a page is refused by name.
const maxResponseBytes = 32 << 20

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

// An answer that receives nothing this long is stopped; one that keeps arriving runs to the caller's deadline.
const StallTimeout = 30 * time.Second

// Etherscan's largest page: a page or offset of zero takes it.
const maxPageRows = 10000

// baseURL "" means the public endpoint; rps <= 0 disables limiting; a nil base uses httpclient.DefaultTransport.
func NewClient(baseURL, apiKey string, rps float64, base http.RoundTripper) *Client {
	return newClient(baseURL, apiKey, rps, base, StallTimeout)
}

func newClient(baseURL, apiKey string, rps float64, base http.RoundTripper, stall time.Duration) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		http: &http.Client{
			// Inside the limiter: a request waiting its turn has not stalled.
			Transport:     httpclient.NewRateLimitedTransport(rps, httpclient.StallTransport{Base: base, Idle: stall}),
			CheckRedirect: httpclient.RefuseRedirect,
		},
	}
}

// Rows are counted as they decode, so a body of empty rows never decodes into gigabytes.
func pageRows[T any](action string, result json.RawMessage, page, offset int) ([]T, error) {
	if trimmed := bytes.TrimSpace(result); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	limit := maxPageRows
	if page > 0 && offset > 0 {
		limit = min(offset, maxPageRows)
	}
	rows, err := httpclient.DecodeRows[T](result, limit)
	if err != nil {
		return nil, fmt.Errorf("etherscan %s: malformed result: %w", action, err)
	}
	return rows, nil
}

// Etherscan serves every field as a string; fields an action lacks decode empty.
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

// Oldest first, within [startBlock, endBlock].
func (c *Client) ListNormalTransactions(ctx context.Context, chainID int64, address string, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	return c.list(ctx, chainID, "txlist", url.Values{"address": {address}}, startBlock, endBlock, page, offset)
}

// Every internal transfer in the range, any address; page/offset <= 0 takes Etherscan's defaults.
func (c *Client) ListInternalTransactionsByBlockRange(ctx context.Context, chainID int64, startBlock, endBlock int64, page, offset int) ([]Transaction, error) {
	return c.list(ctx, chainID, "txlistinternal", nil, startBlock, endBlock, page, offset)
}

// Oldest first, within [startBlock, endBlock].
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
	resp, err := httpclient.Do(c.http, req)
	if err != nil {
		return nil, redactedTransportError(action, "transport request", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("etherscan %s: HTTP %s", action, resp.Status)
	}

	body, err := httpclient.ReadBody(resp.Body, maxResponseBytes)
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

	return pageRows[Transaction](action, envelope.Result, page, offset)
}

// module=account fails through status/message, module=proxy through a JSON-RPC error object; one struct decodes both.
type response struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// A detail that fails to decode is joined, not dropped; the API key never appears here.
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
