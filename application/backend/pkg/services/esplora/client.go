// Package esplora is a thin client for the Esplora HTTP API, the address-history
// index this deployment uses for Bitcoin.
//
// # Why Esplora rather than the node
//
// EVM history comes from Etherscan and Tron's from Tronscan, because a full node
// answers "what is in this block" but not "what has this address ever done".
// Bitcoin Core is the same: without an address index it cannot enumerate a
// wallet's history at all, and enabling one is a re-index of the entire chain.
// Esplora is the equivalent index, is open source, and is self-hostable — which
// matters for a single-tenant deployment that should not depend on a third party
// to know its own balances.
//
// Transport concerns only: rate limiting, pagination, decoding. No wallet or
// ledger knowledge lives here.
package esplora

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fiatless/pkg/httpclient"
)

// DefaultBaseURL is Blockstream's public instance. A deployment that cares about
// availability or privacy should point this at its own Esplora.
const DefaultBaseURL = "https://blockstream.info/api"

// DefaultTestnetBaseURL is the same operator's testnet index.
const DefaultTestnetBaseURL = "https://blockstream.info/testnet/api"

var (
	ErrRateLimited = errors.New("esplora: rate limited")
	ErrNotFound    = errors.New("esplora: not found")
)

type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient builds an Esplora client. baseURL "" means the public mainnet
// endpoint; rps <= 0 disables client-side rate limiting; base nil uses
// http.DefaultTransport.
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

// Status is a transaction's confirmation state.
type Status struct {
	Confirmed   bool   `json:"confirmed"`
	BlockHeight int64  `json:"block_height"`
	BlockHash   string `json:"block_hash"`
	BlockTime   int64  `json:"block_time"`
}

// Vin is one spent input. Prevout carries the SPENT output, which is where an
// input's address and value actually live — they are not in the spending
// transaction, and without them a debit cannot be attributed to anyone.
type Vin struct {
	TxID       string `json:"txid"`
	Vout       uint32 `json:"vout"`
	Prevout    *Vout  `json:"prevout"`
	IsCoinbase bool   `json:"is_coinbase"`
	Sequence   uint64 `json:"sequence"`
}

// Vout is one created output.
type Vout struct {
	ScriptPubKey        string `json:"scriptpubkey"`
	ScriptPubKeyAddress string `json:"scriptpubkey_address"`
	ScriptPubKeyType    string `json:"scriptpubkey_type"`
	Value               int64  `json:"value"`
}

// Transaction is one Esplora transaction record.
//
// Value is int64 SATOSHIS on the wire — Esplora does not use decimal BTC, which
// removes an entire class of rounding bug that a float64 BTC field would invite.
type Transaction struct {
	TxID     string `json:"txid"`
	Version  int    `json:"version"`
	Locktime uint32 `json:"locktime"`
	Vin      []Vin  `json:"vin"`
	Vout     []Vout `json:"vout"`
	Size     int    `json:"size"`
	Weight   int    `json:"weight"`
	Fee      int64  `json:"fee"`
	Status   Status `json:"status"`
}

// ListAddressTransactions returns one page of an address's CONFIRMED history,
// newest first, resuming after lastSeenTxID.
//
// # Why the cursor is a transaction id rather than a height
//
// Esplora pages by `last_seen_txid`, not by block. That is why the caller
// resumes on a transaction id (historybackfill/bitcoin's Discovery threads one
// through as lastSeenTxID): a height cursor cannot resume inside a block, and a
// Bitcoin address can easily have more than one page of history in a single
// block. This endpoint returns 25 rows per page and the caller stops when a page
// is short.
//
// The /chain/ path deliberately excludes mempool transactions. History sync must
// only ever record confirmed money; an unconfirmed transaction that later
// vanishes would leave a credit with no chain behind it.
func (c *Client) ListAddressTransactions(
	ctx context.Context, address, lastSeenTxID string,
) ([]Transaction, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return nil, errors.New("esplora: address is required")
	}
	// The address is placed in the PATH, so it must be escaped. A bech32 address
	// is safe, but escaping is not conditional on the caller having sent one.
	path := "/address/" + url.PathEscape(address) + "/txs/chain"
	if trimmed := strings.TrimSpace(lastSeenTxID); trimmed != "" {
		path += "/" + url.PathEscape(strings.TrimPrefix(trimmed, "0x"))
	}
	var out []Transaction
	if err := c.get(ctx, path, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TipHeight returns the index's current chain tip.
//
// It is the safety bound on a backfill: history may only be trusted up to a
// height the index has actually reached, and an index lagging the node would
// otherwise look like an address with no recent activity.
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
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

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("esplora %s: build request: %w", path, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("esplora %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError(path, resp); err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("esplora %s: read response: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("esplora %s: malformed response: %w", path, err)
	}
	return nil
}

// statusError maps HTTP status onto errors the caller can branch on.
//
// Rate limiting is distinguished from every other failure because the engine
// must back off rather than treat a throttled window as "no history" — which is
// what an undifferentiated error would look like after the retry budget ran out.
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
