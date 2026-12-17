package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/services/esplora"
)

// A shorter page means the walk is done.
const esploraPageSize = esplora.PageSize

const addressStatsTimeout = 30 * time.Second

type EsploraDiscovery struct {
	client  *esplora.Client
	baseURL string
	http    *http.Client
}

// rps <= 0 disables client-side rate limiting. No default: a public index learns every address the install owns.
func NewEsploraDiscovery(baseURL string, rps float64) (*EsploraDiscovery, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil, errors.New("Bitcoin history discovery requires an Esplora URL")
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

// Transactions pages newest first, resuming below lastSeenTxID.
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
			TxID:      strings.TrimSpace(row.TxID),
			Height:    row.Status.BlockHeight,
			Confirmed: row.Status.Confirmed,
		})
	}
	// A short page; ending the walk early is what ConfirmedCount catches.
	page.Exhausted = len(rows) < esploraPageSize
	return page, nil
}

func (d *EsploraDiscovery) TipHeight(ctx context.Context) (int64, error) {
	if d == nil || d.client == nil {
		return 0, errors.New("Bitcoin history discovery is not composed")
	}
	return d.client.TipHeight(ctx)
}

// chain_stats counts confirmed history only, which is all the walk can be held to.
type addressStats struct {
	ChainStats struct {
		TxCount      *int64 `json:"tx_count"`
		FundedTxoSum *int64 `json:"funded_txo_sum"`
		SpentTxoSum  *int64 `json:"spent_txo_sum"`
	} `json:"chain_stats"`
}

func (d *EsploraDiscovery) addressStats(ctx context.Context, address string) (addressStats, error) {
	if d == nil || d.http == nil {
		return addressStats{}, errors.New("Bitcoin history discovery is not composed")
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return addressStats{}, errors.New("Bitcoin history discovery requires an address")
	}
	endpoint := d.baseURL + "/address/" + url.PathEscape(address)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return addressStats{}, fmt.Errorf("esplora address stats: build request: %w", err)
	}
	response, err := httpclient.Do(d.http, request)
	if err != nil {
		return addressStats{}, fmt.Errorf("esplora address stats: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		return addressStats{}, esplora.ErrRateLimited
	case response.StatusCode == http.StatusNotFound:
		return addressStats{}, esplora.ErrNotFound
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return addressStats{}, &historybackfill.StatusError{
			Code: response.StatusCode,
			Err:  fmt.Errorf("esplora address stats: http %d", response.StatusCode),
		}
	}
	body, err := httpclient.ReadBody(response.Body, 1<<20)
	if err != nil {
		return addressStats{}, fmt.Errorf("esplora address stats: read response: %w", err)
	}
	var stats addressStats
	if err := json.Unmarshal(body, &stats); err != nil {
		return addressStats{}, fmt.Errorf("esplora address stats: malformed response: %w", err)
	}
	return stats, nil
}

// Satoshis in the address's confirmed outputs at the index's tip, which the answer does not name.
func (d *EsploraDiscovery) ConfirmedBalance(ctx context.Context, address string) (int64, error) {
	stats, err := d.addressStats(ctx, address)
	if err != nil {
		return 0, err
	}
	funded, spent := stats.ChainStats.FundedTxoSum, stats.ChainStats.SpentTxoSum
	// Pointers: a missing sum decoding as 0 would invent a balance.
	if funded == nil || spent == nil || *spent < 0 || *funded < *spent {
		return 0, errors.New("esplora address stats: response carries no confirmed balance")
	}
	return *funded - *spent, nil
}

func (d *EsploraDiscovery) ConfirmedCount(ctx context.Context, address string) (int64, error) {
	stats, err := d.addressStats(ctx, address)
	if err != nil {
		return 0, err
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
	response, err := httpclient.Do(d.http, request)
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
	body, err := httpclient.ReadBody(response.Body, 4<<10)
	if err != nil {
		return "", fmt.Errorf("esplora block hash: read response: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}
