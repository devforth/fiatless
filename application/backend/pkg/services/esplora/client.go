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

// A page is 25 whole transactions, witnesses and their scripts' asm in hex: 25 standard inscriptions pass 32 MiB.
const MaxResponseBytes = 256 << 20

// Esplora's fixed /txs/chain page (electrs' CHAIN_TXS_PER_PAGE); a short page ends the walk.
const PageSize = 25

type Client struct {
	baseURL string
	http    *http.Client
}

// baseURL "" means the public mainnet endpoint; rps <= 0 disables limiting; a nil base uses httpclient.DefaultTransport.
func NewClient(baseURL string, rps float64, base http.RoundTripper) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: httpclient.NewRateLimitedTransport(rps, base),
		},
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
	body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	rows, err := httpclient.DecodeRows[Transaction](body, PageSize)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: malformed response: %w", path, err)
	}
	return rows, nil
}

// The backfill's safety bound: an index lagging the node would look like an address with no recent activity.
func (c *Client) TipHeight(ctx context.Context) (int64, error) {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, c.baseURL+"/blocks/tip/height", nil)
	if err != nil {
		return 0, fmt.Errorf("esplora tip height: build request: %w", err)
	}
	resp, err := c.http.Do(req)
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

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: build request: %w", path, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError(path, resp); err != nil {
		return nil, err
	}
	body, err := httpclient.ReadBody(resp.Body, MaxResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("esplora %s: read response: %w", path, err)
	}
	return body, nil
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
