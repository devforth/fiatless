package bitcoin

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

	"fiatless/internal/historybackfill"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/services/esplora"
)

// esploraPageSize is what /address/:addr/txs/chain returns per page, fixed
// server-side; a short page is the index's own statement that the walk is done.
const esploraPageSize = 25

// addressStatsTimeout bounds the calls this type makes outside the shared client.
const addressStatsTimeout = 30 * time.Second

// EsploraDiscovery answers the adapter's questions of an address index, via
// the shared pkg/services/esplora client where it can.
type EsploraDiscovery struct {
	client  *esplora.Client
	baseURL string
	http    *http.Client
}

// NewEsploraDiscovery builds the index client. baseURL "" means the public
// mainnet endpoint; rps <= 0 disables client-side rate limiting.
func NewEsploraDiscovery(baseURL string, rps float64) (*EsploraDiscovery, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = esplora.DefaultBaseURL
	}
	return &EsploraDiscovery{
		client:  esplora.NewClient(trimmed, rps, nil),
		baseURL: trimmed,
		http: &http.Client{
			Timeout:   addressStatsTimeout,
			Transport: httpclient.NewRateLimitedTransport(rps, nil),
		},
	}, nil
}

var _ Discovery = (*EsploraDiscovery)(nil)

// Transactions returns one page of an address's confirmed history, newest first,
// resuming below lastSeenTxID.
func (d *EsploraDiscovery) Transactions(
	ctx context.Context, address, lastSeenTxID string,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Bitcoin history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" {
		return DiscoveryPage{}, errors.New("Bitcoin history discovery requires an address")
	}
	rows, err := d.client.ListAddressTransactions(ctx, address, lastSeenTxID)
	if err != nil {
		return DiscoveryPage{}, err
	}
	page := DiscoveryPage{Transactions: make([]DiscoveredTransaction, 0, len(rows))}
	for _, row := range rows {
		page.Transactions = append(page.Transactions, DiscoveredTransaction{
			// Verbatim: the resume point goes back out as it came in.
			TxID:      strings.TrimSpace(row.TxID),
			Height:    row.Status.BlockHeight,
			Confirmed: row.Status.Confirmed,
		})
	}
	// A short page; ending the walk early is what ConfirmedCount catches.
	page.Exhausted = len(rows) < esploraPageSize
	return page, nil
}

// TipHeight is the height the index itself has read to.
func (d *EsploraDiscovery) TipHeight(ctx context.Context) (int64, error) {
	if d == nil || d.client == nil {
		return 0, errors.New("Bitcoin history discovery is not composed")
	}
	return d.client.TipHeight(ctx)
}

// addressStats is the subset of /address/:addr this lane reads: chain_stats
// counts confirmed history only, which is all the walk can be held to.
type addressStats struct {
	ChainStats struct {
		TxCount *int64 `json:"tx_count"`
	} `json:"chain_stats"`
}

// ConfirmedCount is the index's own count of an address's confirmed
// transactions.
func (d *EsploraDiscovery) ConfirmedCount(ctx context.Context, address string) (int64, error) {
	if d == nil || d.http == nil {
		return 0, errors.New("Bitcoin history discovery is not composed")
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return 0, errors.New("Bitcoin history discovery requires an address")
	}
	endpoint := d.baseURL + "/address/" + url.PathEscape(address)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("esplora address stats: build request: %w", err)
	}
	response, err := d.http.Do(request)
	if err != nil {
		return 0, fmt.Errorf("esplora address stats: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		return 0, esplora.ErrRateLimited
	case response.StatusCode == http.StatusNotFound:
		return 0, esplora.ErrNotFound
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return 0, &historybackfill.StatusError{
			Code: response.StatusCode,
			Err:  fmt.Errorf("esplora address stats: http %d", response.StatusCode),
		}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("esplora address stats: read response: %w", err)
	}
	var stats addressStats
	if err := json.Unmarshal(body, &stats); err != nil {
		return 0, fmt.Errorf("esplora address stats: malformed response: %w", err)
	}
	if stats.ChainStats.TxCount == nil {
		// A pointer: a missing count decoding as 0 would hold the walk to nothing.
		return 0, errors.New("esplora address stats: response carries no chain_stats.tx_count")
	}
	if *stats.ChainStats.TxCount < 0 {
		return 0, fmt.Errorf(
			"esplora address stats: negative confirmed count %d", *stats.ChainStats.TxCount)
	}
	return *stats.ChainStats.TxCount, nil
}

// BlockHashAt returns the block hash the INDEX has at one height: an empty
// base URL falls back to the public mainnet endpoint, which would answer a
// signet address with an empty history and mark the wallet completed.
func (d *EsploraDiscovery) BlockHashAt(ctx context.Context, height int64) (string, error) {
	if d == nil || d.http == nil {
		return "", errors.New("Bitcoin history discovery is not composed")
	}
	if height < 0 {
		return "", fmt.Errorf("esplora block height %d is negative", height)
	}
	endpoint := fmt.Sprintf("%s/block-height/%d", d.baseURL, height)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("esplora block hash: build request: %w", err)
	}
	response, err := d.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("esplora block hash: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		return "", esplora.ErrRateLimited
	case response.StatusCode == http.StatusNotFound:
		return "", esplora.ErrNotFound
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return "", &historybackfill.StatusError{
			Code: response.StatusCode,
			Err:  fmt.Errorf("esplora block hash: http %d", response.StatusCode),
		}
	}
	// The endpoint answers with the bare hash as text.
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<10))
	if err != nil {
		return "", fmt.Errorf("esplora block hash: read response: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}
