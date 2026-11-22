package tronscan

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

	"fiatless/pkg/chainhash"
	"fiatless/pkg/httpclient"
)

const DefaultBaseURL = "https://apilist.tronscanapi.com"

const apiKeyHeader = "TRON-PRO-API-KEY"

// An /api/transaction row can carry its transaction's call data and memo, up to 500 KB a transaction, so a page
// can pass 32 MiB. Every other answer is kilobytes and keeps 32 MiB. Rows decode a row at a time, no more than asked.
const (
	MaxResponseBytes = 256 << 20
	maxOtherBytes    = 32 << 20
	// /api/block by number names one block: far more is a broken index.
	maxBlockRows = 50
)

// An answer that receives nothing this long is stopped; one that keeps arriving runs to the caller's deadline.
const StallTimeout = 30 * time.Second

var ErrRateLimited = errors.New("tronscan: rate limited")

// Tronscan answers some errors as HTTP 200; without its list or its total, an answer is no page at all.
var ErrNotAPage = errors.New("the answer names no list or no total")

// StatusError is a non-200 answer. Path is the API path asked, never the base URL, which can carry a key.
type StatusError struct {
	Path string
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("tronscan %s: HTTP %d %s", e.Path, e.Code, http.StatusText(e.Code))
}

func (e *StatusError) HTTPStatusCode() int { return e.Code }

// Tronscan answers its rate limit with 429 or 403.
func (e *StatusError) Unwrap() error {
	if e.Code == http.StatusTooManyRequests || e.Code == http.StatusForbidden {
		return ErrRateLimited
	}
	return nil
}

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// baseURL "" means the public endpoint; rps <= 0 disables limiting; a nil base uses httpclient.DefaultTransport.
func NewClient(baseURL, apiKey string, rps float64, base http.RoundTripper) *Client {
	return newClient(baseURL, apiKey, rps, base, StallTimeout)
}

func newClient(baseURL, apiKey string, rps float64, base http.RoundTripper, stall time.Duration) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	// Every path starts /api/: a base ending in / or /api would ask //api/... or /api/api/..., which Tronscan answers 404.
	baseURL = strings.TrimRight(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/api"), "/")
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		// Inside the limiter: a request waiting its turn has not stalled.
		http: &http.Client{Transport: httpclient.NewRateLimitedTransport(rps,
			httpclient.StallTransport{Base: base, Idle: stall})},
	}
}

// A page's rows, refused past limit before the rest decode: a body of empty rows decodes into gigabytes.
// Absent or null is no page.
func pageRows[T any](path string, raw json.RawMessage, limit int) (*[]T, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	rows, err := httpclient.DecodeRows[T](raw, max(limit, 1))
	if err != nil {
		return nil, fmt.Errorf("tronscan %s: malformed response: %w", path, err)
	}
	return &rows, nil
}

type TokenInfo struct {
	TokenDecimal int `json:"tokenDecimal"`
}

// Tronscan answers "confirmed": true on one endpoint and 1 on another.
type FlexBool bool

func (b *FlexBool) UnmarshalJSON(data []byte) error {
	switch strings.TrimSpace(string(data)) {
	case "null":
		return nil
	case "true", "1", `"true"`, `"1"`:
		*b = true
		return nil
	case "false", "0", `"false"`, `"0"`:
		*b = false
		return nil
	}
	return fmt.Errorf("tronscan: cannot read %s as a boolean", data)
}

// Tronscan caps total at 10000; under-reporting would let verifyWalkCoverage complete an unread wallet.
func listed[T any](path string, total *int64, rangeTotal int64, rows *[]T) (int64, []T, error) {
	if total == nil || rows == nil {
		return 0, nil, fmt.Errorf("tronscan %s: %w", path, ErrNotAPage)
	}
	return max(*total, rangeTotal), *rows, nil
}

type TRC20Transfer struct {
	TransactionID   string    `json:"transaction_id"`
	Block           int64     `json:"block"`
	BlockTS         int64     `json:"block_ts"` // milliseconds
	FromAddress     string    `json:"from_address"`
	ToAddress       string    `json:"to_address"`
	Quant           string    `json:"quant"` // raw integer amount
	ContractAddress string    `json:"contract_address"`
	Confirmed       FlexBool  `json:"confirmed"`
	Revert          FlexBool  `json:"revert"`
	ContractRet     string    `json:"contractRet"`
	FinalResult     string    `json:"finalResult"`
	EventType       string    `json:"event_type"`
	TokenInfo       TokenInfo `json:"tokenInfo"`
}

type TRC20Page struct {
	Total     int64
	Transfers []TRC20Transfer
}

// startTS and endTS are milliseconds (0 means unbounded); start is the page offset.
func (c *Client) ListTRC20Transfers(ctx context.Context, address, contract string, startTS, endTS int64, start, limit int) (TRC20Page, error) {
	// A history read: a payout's lookup on the same limiter goes first.
	ctx = httpclient.WithBackgroundPriority(ctx)
	q := url.Values{
		"relatedAddress":   {address},
		"contract_address": {contract},
		"start":            {strconv.Itoa(start)},
		"limit":            {strconv.Itoa(limit)},
		"sort":             {"-timestamp"},
		"count":            {"true"},
	}
	if startTS > 0 {
		q.Set("start_timestamp", strconv.FormatInt(startTS, 10))
	}
	if endTS > 0 {
		q.Set("end_timestamp", strconv.FormatInt(endTS, 10))
	}

	const path = "/api/token_trc20/transfers"
	var envelope struct {
		Total      *int64 `json:"total"`
		RangeTotal int64  `json:"rangeTotal"`
		// The documented field is token_transfers; some deployments answer with data.
		TokenTransfers json.RawMessage `json:"token_transfers"`
		Data           json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, path, q, &envelope); err != nil {
		return TRC20Page{}, err
	}
	transfers, err := pageRows[TRC20Transfer](path, envelope.TokenTransfers, limit)
	if err != nil {
		return TRC20Page{}, err
	}
	data, err := pageRows[TRC20Transfer](path, envelope.Data, limit)
	if err != nil {
		return TRC20Page{}, err
	}
	if transfers == nil || (len(*transfers) == 0 && data != nil) {
		transfers = data
	}
	total, rows, err := listed(path, envelope.Total, envelope.RangeTotal, transfers)
	if err != nil {
		return TRC20Page{}, err
	}
	return TRC20Page{Total: total, Transfers: rows}, nil
}

// Older deployments name a few fields differently; both spellings decode.
type TRXTransfer struct {
	Hash           string      `json:"hash"`
	Block          int64       `json:"block"`
	BlockTimestamp int64       `json:"block_timestamp"` // milliseconds
	Timestamp      int64       `json:"timestamp"`       // legacy spelling
	From           string      `json:"from"`
	To             string      `json:"to"`
	LegacyFrom     string      `json:"transferFromAddress"`
	LegacyTo       string      `json:"transferToAddress"`
	Amount         json.Number `json:"amount"` // SUN (10^-6 TRX)
	Confirmed      FlexBool    `json:"confirmed"`
	Revert         FlexBool    `json:"revert"`
	ContractRet    string      `json:"contract_ret"`
	ContractType   string      `json:"contract_type"`
	Direction      int         `json:"direction"`
	Decimals       int         `json:"decimals"`
}

func (t TRXTransfer) TimestampMS() int64 {
	if t.BlockTimestamp > 0 {
		return t.BlockTimestamp
	}
	return t.Timestamp
}

func (t TRXTransfer) Sender() string {
	if t.From != "" {
		return t.From
	}
	return t.LegacyFrom
}

func (t TRXTransfer) Recipient() string {
	if t.To != "" {
		return t.To
	}
	return t.LegacyTo
}

// Only where the row sits is read: discovery finds which blocks, and the node supplies every ledger value.
type TransactionRow struct {
	Block int64 `json:"block"`
	// The block's time in ms, which end_timestamp filters on, inclusive.
	Timestamp int64 `json:"timestamp"`
}

type TransactionPage struct {
	Total int64
	Rows  []TransactionRow
}

// Every contract type (TRC-10 and freezes too); extra blocks are safe, importBlocks keeps only the wallet's transactions.
func (c *Client) ListTransactions(ctx context.Context, address string, startTS, endTS int64, start, limit int) (TransactionPage, error) {
	// A history read: a payout's lookup on the same limiter goes first.
	ctx = httpclient.WithBackgroundPriority(ctx)
	q := url.Values{
		"address": {address},
		"start":   {strconv.Itoa(start)},
		"limit":   {strconv.Itoa(limit)},
		"count":   {"true"},
		"sort":    {"-timestamp"},
	}
	if startTS > 0 {
		q.Set("start_timestamp", strconv.FormatInt(startTS, 10))
	}
	if endTS > 0 {
		q.Set("end_timestamp", strconv.FormatInt(endTS, 10))
	}
	var envelope struct {
		Total      *int64          `json:"total"`
		RangeTotal int64           `json:"rangeTotal"`
		Data       json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, transactionsPath, q, &envelope); err != nil {
		return TransactionPage{}, err
	}
	data, err := pageRows[TransactionRow](transactionsPath, envelope.Data, limit)
	if err != nil {
		return TransactionPage{}, err
	}
	total, rows, err := listed(transactionsPath, envelope.Total, envelope.RangeTotal, data)
	if err != nil {
		return TransactionPage{}, err
	}
	return TransactionPage{Total: total, Rows: rows}, nil
}

const transactionsPath = "/api/transaction"

const transactionInfoPath = "/api/transaction-info"

// TransactionKnown asks for one transaction by id. Tronscan answers {} for an id it does not hold and for a held id
// spelled in upper case, so the id is asked in Tron's spelling; an answer that is neither {} nor that transaction is
// no answer.
func (c *Client) TransactionKnown(ctx context.Context, txID string) (bool, error) {
	id, err := chainhash.Transaction(chainhash.Tron, txID)
	if err != nil {
		return false, fmt.Errorf("tronscan %s: %w", transactionInfoPath, err)
	}
	var answer map[string]json.RawMessage
	if err := c.get(ctx, transactionInfoPath, url.Values{"hash": {id}}, &answer); err != nil {
		return false, err
	}
	// Not nil: a null body is no answer.
	if answer != nil && len(answer) == 0 {
		return false, nil
	}
	var hash string
	if raw, named := answer["hash"]; !named || json.Unmarshal(raw, &hash) != nil || !strings.EqualFold(hash, id) {
		return false, fmt.Errorf("tronscan %s: the answer names no transaction %s", transactionInfoPath, id)
	}
	return true, nil
}

// LatestBlock is the newest block Tronscan has indexed.
func (c *Client) LatestBlock(ctx context.Context) (int64, error) {
	q := url.Values{"sort": {"-number"}, "start": {"0"}, "limit": {"1"}}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, "/api/block", q, &envelope); err != nil {
		return 0, err
	}
	blocks, err := pageRows[struct {
		Number int64 `json:"number"`
	}]("/api/block", envelope.Data, 1)
	if err != nil {
		return 0, err
	}
	if blocks == nil || len(*blocks) == 0 {
		return 0, errors.New("tronscan /api/block: no block in the response")
	}
	return (*blocks)[0].Number, nil
}

type Block struct {
	Number int64  `json:"number"`
	Hash   string `json:"hash"`
}

// BlockByNumber is the block Tronscan lists at number; false when it lists none there.
func (c *Client) BlockByNumber(ctx context.Context, number int64) (Block, bool, error) {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, "/api/block", url.Values{"number": {strconv.FormatInt(number, 10)}}, &envelope); err != nil {
		return Block{}, false, err
	}
	blocks, err := pageRows[struct {
		// A row with no number is no answer about block 0.
		Number *int64 `json:"number"`
		Hash   string `json:"hash"`
	}]("/api/block", envelope.Data, maxBlockRows)
	if err != nil || blocks == nil {
		return Block{}, false, err
	}
	for _, block := range *blocks {
		if block.Number != nil && *block.Number == number {
			return Block{Number: number, Hash: block.Hash}, true, nil
		}
	}
	return Block{}, false, nil
}

type TRXPage struct {
	Total     int64
	Transfers []TRXTransfer
}

func (c *Client) ListTRXTransfers(ctx context.Context, address string, startTS, endTS int64, start, limit int) (TRXPage, error) {
	// A history read: a payout's lookup on the same limiter goes first.
	ctx = httpclient.WithBackgroundPriority(ctx)
	q := url.Values{
		"address":   {address},
		"start":     {strconv.Itoa(start)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"0"},
		"reverse":   {"true"},
		"fee":       {"true"},
		// Tronscan omits total unless asked, and history needs it to prove coverage.
		"count":      {"true"},
		"db_version": {"1"},
	}
	if startTS > 0 {
		q.Set("start_timestamp", strconv.FormatInt(startTS, 10))
	}
	if endTS > 0 {
		q.Set("end_timestamp", strconv.FormatInt(endTS, 10))
	}

	var envelope struct {
		Total      *int64          `json:"total"`
		RangeTotal int64           `json:"rangeTotal"` // total is capped at 10000
		Data       json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, "/api/transfer/trx", q, &envelope); err != nil {
		return TRXPage{}, err
	}
	data, err := pageRows[TRXTransfer]("/api/transfer/trx", envelope.Data, limit)
	if err != nil {
		return TRXPage{}, err
	}
	total, rows, err := listed("/api/transfer/trx", envelope.Total, envelope.RangeTotal, data)
	if err != nil {
		return TRXPage{}, err
	}
	return TRXPage{Total: total, Transfers: rows}, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path+"?"+q.Encode(), nil)
	if err != nil {
		return fmt.Errorf("tronscan %s: build request: %w", path, err)
	}
	if c.apiKey != "" {
		req.Header.Set(apiKeyHeader, c.apiKey)
	}
	resp, err := httpclient.Do(c.http, req)
	if err != nil {
		return fmt.Errorf("tronscan %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Path: path, Code: resp.StatusCode}
	}
	limit := int64(maxOtherBytes)
	if path == transactionsPath {
		limit = MaxResponseBytes
	}
	body, err := httpclient.ReadBody(resp.Body, limit)
	if err != nil {
		return fmt.Errorf("tronscan %s: read response: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tronscan %s: malformed response: %w", path, err)
	}
	return nil
}
