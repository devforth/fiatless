// Package esplora reads Bitcoin address history: Core has no address index, and enabling one is a full re-index.
package esplora

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fiatless/pkg/httpclient"
)

const DefaultBaseURL = "https://blockstream.info/api"

const DefaultTestnetBaseURL = "https://blockstream.info/testnet/api"

var (
	ErrRateLimited = errors.New("esplora: rate limited")
	ErrNotFound    = errors.New("esplora: not found")
)

// The longest value one row may hold: a 4 MB tapscript's asm runs to some 52 MB; a page of 25 such rows is
// read a row at a time, keeping txid and status.
const MaxValueBytes = 256 << 20

// Esplora's fixed /txs/chain page (electrs' CHAIN_TXS_PER_PAGE); a short page ends the walk.
const PageSize = 25

type Client struct {
	baseURL string
	http    *http.Client
	// MaxValueBytes; a test lowers it.
	maxValueBytes int64
}

// An answer that receives nothing this long is stopped; one that keeps arriving runs to the caller's deadline:
// a page of 25 of the largest rows needs some 43 MB/s to arrive in 30 s.
const StallTimeout = 30 * time.Second

// baseURL "" means the public mainnet endpoint; rps <= 0 disables limiting; a nil base uses httpclient.DefaultTransport.
func NewClient(baseURL string, rps float64, base http.RoundTripper) *Client {
	return newClient(baseURL, rps, base, StallTimeout)
}

func newClient(baseURL string, rps float64, base http.RoundTripper, stall time.Duration) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		// Inside the limiter: a request waiting its turn has not stalled.
		http: &http.Client{Transport: httpclient.NewRateLimitedTransport(rps,
			httpclient.StallTransport{Base: base, Idle: stall})},
		maxValueBytes: MaxValueBytes,
	}
}

type Status struct {
	Confirmed   bool   `json:"confirmed"`
	BlockHeight int64  `json:"block_height"`
	BlockHash   string `json:"block_hash"`
	BlockTime   int64  `json:"block_time"`
}

// Only where the transaction sits: the node supplies its contents, and an unread vin or vout allocates nothing.
type Transaction struct {
	TxID   string `json:"txid"`
	Status Status `json:"status"`
}

// Pages by last_seen_txid (a block can hold more than a page), 25 rows newest first; a short page ends it.
// /chain/ excludes mempool: history records confirmed money only.
func (c *Client) ListAddressTransactions(
	ctx context.Context, address, lastSeenTxID string,
) ([]Transaction, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return nil, errors.New("esplora: address is required")
	}
	path := "/address/" + url.PathEscape(address) + "/txs/chain"
	if trimmed := strings.TrimSpace(lastSeenTxID); trimmed != "" {
		path += "/" + url.PathEscape(strings.TrimPrefix(trimmed, "0x"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: build request: %w", path, err)
	}
	resp, err := httpclient.Do(c.http, req)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError(path, resp); err != nil {
		return nil, err
	}
	rows, err := readRows(httpclient.NewJSONStream(resp.Body, c.maxValueBytes))
	if err != nil {
		return nil, fmt.Errorf("esplora %s: malformed response: %w", path, err)
	}
	return rows, nil
}

// Counted as they arrive: past PageSize nothing more is read, and of each row only txid and status are kept.
func readRows(stream *httpclient.JSONStream) ([]Transaction, error) {
	if err := stream.Open('['); err != nil {
		return nil, err
	}
	var rows []Transaction
	err := stream.Elements(func() error {
		if len(rows) == PageSize {
			return fmt.Errorf("%w: more than %d", httpclient.ErrTooManyRows, PageSize)
		}
		var row Transaction
		if err := stream.Open('{'); err != nil {
			return err
		}
		if err := stream.Fields(func(key string) error {
			switch key {
			case "txid":
				return stream.Decode(&row.TxID)
			case "status":
				return stream.Decode(&row.Status)
			}
			return stream.Skip()
		}); err != nil {
			return err
		}
		rows = append(rows, row)
		return nil
	})
	return rows, err
}

// The backfill's safety bound: an index lagging the node would look like an address with no recent activity.
func (c *Client) TipHeight(ctx context.Context) (int64, error) {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, c.baseURL+"/blocks/tip/height", nil)
	if err != nil {
		return 0, fmt.Errorf("esplora tip height: build request: %w", err)
	}
	resp, err := httpclient.Do(c.http, req)
	if err != nil {
		return 0, fmt.Errorf("esplora tip height: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError("/blocks/tip/height", resp); err != nil {
		return 0, err
	}
	body, err := httpclient.ReadBody(resp.Body, 1<<10)
	if err != nil {
		return 0, fmt.Errorf("esplora tip height: read response: %w", err)
	}
	var height int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(body)), "%d", &height); err != nil {
		return 0, fmt.Errorf("esplora tip height: malformed response %q", string(body))
	}
	if height < 0 {
		return 0, fmt.Errorf("esplora tip height: negative height %d", height)
	}
	return height, nil
}

// Rate limiting is distinguished so the engine backs off instead of reading a throttled window as "no history".
func statusError(path string, resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w (%s, HTTP %s)", ErrRateLimited, path, resp.Status)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w (%s)", ErrNotFound, path)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("esplora %s: HTTP %s", path, resp.Status)
	}
	return nil
}
