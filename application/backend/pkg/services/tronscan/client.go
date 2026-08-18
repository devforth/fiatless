// Package tronscan is a thin client for the public Tronscan API
// (https://docs.tronscan.org). It serves the wallet history sync's two Tron
// streams: TRC20 transfer events and native TRX transfers. Transport concerns
// only — rate limiting, auth header, decoding; no wallet or ledger knowledge.
package tronscan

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

const DefaultBaseURL = "https://apilist.tronscanapi.com"

// apiKeyHeader is Tronscan's auth header. The key raises rate limits; requests
// work without one.
const apiKeyHeader = "TRON-PRO-API-KEY"

var ErrRateLimited = errors.New("tronscan: rate limited")

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// NewClient builds a Tronscan client. baseURL "" means the public endpoint;
// rps <= 0 disables client-side rate limiting; base nil uses
// http.DefaultTransport.
func NewClient(baseURL, apiKey string, rps float64, base http.RoundTripper) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: httpclient.NewRateLimitedTransport(rps, base),
		},
	}
}

// TokenInfo is the embedded token metadata of a TRC20 transfer row.
type TokenInfo struct {
	TokenDecimal int `json:"tokenDecimal"`
}

// FlexBool is a JSON boolean that Tronscan spells inconsistently.
//
// The SAME deployment answers /api/token_trc20/transfers with
// "confirmed": true and /api/transfer/trx with "confirmed": 1, for identically
// named fields. Declaring plain bool made every TRX-phase page fail to decode
// with "cannot unmarshal number into Go struct field ... of type bool" -- and
// because that error is not a provider call failure it fell through to the
// history classifier's PERMANENT arm, so on Nile no wallet could ever finish
// its history walk and every one of them became unsweepable. Observed live on
// 2026-08-18; see docs/testnet/2026-08-18-tron-nile-run.md.
//
// The struct comments already anticipated that field NAMES vary between
// deployments. Their TYPES vary too, between endpoints of one deployment.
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

// reportedTotal prefers the uncapped count.
//
// Tronscan caps `total` at 10000 and reports the true figure in `rangeTotal`.
// Taking the LARGER is deliberate: a walk must never be told it has fewer rows
// to read than it really has, because verifyWalkCoverage reads this as proof
// the address was read to its beginning. Under-reporting here marks an
// incomplete history 'completed' and hands an unread wallet to the sweep.
func reportedTotal(total, rangeTotal int64) int64 {
	if rangeTotal > total {
		return rangeTotal
	}
	return total
}

// TRC20Transfer is one row of /api/token_trc20/transfers.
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

// TRC20Page is one page of TRC20 transfers plus the window's total row count.
type TRC20Page struct {
	Total     int64
	Transfers []TRC20Transfer
}

// ListTRC20Transfers returns one newest-first page of the wallet's transfers
// for one TRC20 contract. startTS/endTS bound the window in milliseconds
// (0 means unbounded); start is the page offset.
func (c *Client) ListTRC20Transfers(ctx context.Context, address, contract string, startTS, endTS int64, start, limit int) (TRC20Page, error) {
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

	var envelope struct {
		Total int64 `json:"total"`
		// RangeTotal is the row count that is NOT capped. Tronscan pins `total`
		// at 10000 on mainnet for every busy address while `rangeTotal` reports
		// the real figure -- measured 2026-08-18: three mainnet addresses all
		// returned total=10000 against rangeTotal of 237,965 / 930,188 /
		// 2,688,980. Believing `total` would let a walk that consumed 10000 rows
		// declare a 230,000-row history complete, and history_sync_status
		// 'completed' is what seven sweep sites read as "this address was read
		// to its beginning". On small addresses the two agree exactly.
		RangeTotal int64 `json:"rangeTotal"`
		// The documented field is token_transfers; some deployments answer
		// with data. Accept either.
		TokenTransfers []TRC20Transfer `json:"token_transfers"`
		Data           []TRC20Transfer `json:"data"`
	}
	if err := c.get(ctx, "/api/token_trc20/transfers", q, &envelope); err != nil {
		return TRC20Page{}, err
	}
	transfers := envelope.TokenTransfers
	if len(transfers) == 0 {
		transfers = envelope.Data
	}
	return TRC20Page{Total: reportedTotal(envelope.Total, envelope.RangeTotal), Transfers: transfers}, nil
}

// TRXTransfer is one row of /api/transfer/trx. Older deployments name a few
// fields differently; both spellings decode.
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

// TimestampMS returns the row timestamp in milliseconds, whichever spelling
// the API used.
func (t TRXTransfer) TimestampMS() int64 {
	if t.BlockTimestamp > 0 {
		return t.BlockTimestamp
	}
	return t.Timestamp
}

// Sender returns the from address, whichever spelling the API used.
func (t TRXTransfer) Sender() string {
	if t.From != "" {
		return t.From
	}
	return t.LegacyFrom
}

// Recipient returns the to address, whichever spelling the API used.
func (t TRXTransfer) Recipient() string {
	if t.To != "" {
		return t.To
	}
	return t.LegacyTo
}

// TransactionRow is one row of /api/transaction. Only the block number is read:
// discovery answers WHICH blocks touched an address, and the node supplies every
// value that reaches the ledger.
type TransactionRow struct {
	Block int64 `json:"block"`
}

// TransactionPage is one page of /api/transaction plus its row count.
type TransactionPage struct {
	Total int64
	Rows  []TransactionRow
}

// ListTransactions returns one page of EVERY transaction touching the address,
// whatever contract type it carries.
//
// This replaces /api/transfer/trx for the native phase, for two measured
// reasons (2026-08-18, both nileapi.tronscan.org and apilist.tronscanapi.com):
//
//   - /api/transfer/trx reports NO row count. Not capped -- absent, with
//     `count=true` and `db_version=1` on the query exactly as this client sends
//     them. Its response keys are code, contractMap, data, page_size,
//     tokenInfo. verifyWalkCoverage therefore refused every native walk as
//     unproven, so no Tron wallet could ever reach history_sync_status
//     'completed' on any network, and none could be swept.
//   - /api/transfer/trx only reports TRX transfers. A wallet whose activity is a
//     TRC-10 receive, a freeze, or a delegation had those blocks discovered by
//     nothing, so history could not see them even had the count existed.
//
// /api/transaction answers both: it reports rangeTotal, and it covers every
// contract type. Discovering additional blocks is safe by construction --
// importBlocks keeps only transactions that touch the wallet -- and costs node
// reads, not correctness.
func (c *Client) ListTransactions(ctx context.Context, address string, startTS, endTS int64, start, limit int) (TransactionPage, error) {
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
		Total      int64            `json:"total"`
		RangeTotal int64            `json:"rangeTotal"`
		Data       []TransactionRow `json:"data"`
	}
	if err := c.get(ctx, "/api/transaction", q, &envelope); err != nil {
		return TransactionPage{}, err
	}
	return TransactionPage{Total: reportedTotal(envelope.Total, envelope.RangeTotal), Rows: envelope.Data}, nil
}

// TRXPage is one page of native TRX transfers plus the total row count.
type TRXPage struct {
	Total     int64
	Transfers []TRXTransfer
}

// ListTRXTransfers returns one newest-first page of the wallet's native TRX
// transfers. startTS/endTS bound the window in milliseconds (0 = unbounded).
func (c *Client) ListTRXTransfers(ctx context.Context, address string, startTS, endTS int64, start, limit int) (TRXPage, error) {
	q := url.Values{
		"address":   {address},
		"start":     {strconv.Itoa(start)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"0"},
		"reverse":   {"true"},
		"fee":       {"true"},
		// Tronscan omits `total` unless asked, and history holds this endpoint
		// to its own count to prove a walk covered the range. Without it every
		// native-TRX walk reports total 0 and is refused as unproven. The TRC-20
		// lister has always sent it.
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
		Total      int64         `json:"total"`
		RangeTotal int64         `json:"rangeTotal"` // see TRC-20 note: `total` is capped
		Data       []TRXTransfer `json:"data"`
	}
	if err := c.get(ctx, "/api/transfer/trx", q, &envelope); err != nil {
		return TRXPage{}, err
	}
	return TRXPage{Total: reportedTotal(envelope.Total, envelope.RangeTotal), Transfers: envelope.Data}, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path+"?"+q.Encode(), nil)
	if err != nil {
		return fmt.Errorf("tronscan %s: build request: %w", path, err)
	}
	if c.apiKey != "" {
		req.Header.Set(apiKeyHeader, c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("tronscan %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (%s, HTTP %s)", ErrRateLimited, path, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tronscan %s: HTTP %s", path, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("tronscan %s: read response: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tronscan %s: malformed response: %w", path, err)
	}
	return nil
}
