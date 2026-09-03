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

// esploraPageSize is what /address/:addr/txs/chain returns per page. It is fixed
// server-side and is not a tuning knob, which is why a SHORT page is the index's
// own statement that a walk has reached the bottom of an address's history.
const esploraPageSize = 25

// addressStatsTimeout bounds the one call this type makes outside the shared
// client. It is generous: the call happens once per job.
const addressStatsTimeout = 30 * time.Second

// EsploraDiscovery answers the three questions the adapter asks of an address
// index.
//
// Two of them are the shared pkg/services/esplora client's, reused verbatim so
// there is one place that knows how this API pages and how it spells a
// transaction id. The third — the address's confirmed transaction count, which
// is what a terminal page is held to — is not on that client, so it is fetched
// here against the same base URL.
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
			// Verbatim. Esplora spells a transaction id as bare lowercase hex
			// and rejects the 0x-prefixed form this deployment stores, so the
			// resume point must go back out exactly as it came in.
			TxID:      strings.TrimSpace(row.TxID),
			Height:    row.Status.BlockHeight,
			Confirmed: row.Status.Confirmed,
		})
	}
	// Judged on a SHORT page rather than on any total the index reports here:
	// a short page is a statement about the rows actually returned, and being
	// wrong in the "not exhausted yet" direction costs one more empty request,
	// which the next call resolves. Being wrong the other way ends the walk
	// early, which ConfirmedCount is what catches.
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

// addressStats is the subset of /address/:addr this lane reads.
//
// chain_stats counts CONFIRMED history only; mempool_stats is the unconfirmed
// tail and is deliberately not decoded. Mixing them would inflate the count the
// walk is held to by transactions the confirmed-history endpoint will never
// serve, and the job would then fail as incomplete every time the address had
// anything in flight.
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
	// The address goes in the PATH, so it is escaped. A bech32 address is safe,
	// but escaping is not conditional on the caller having sent one.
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
		// A pointer, and this is why: a missing count decoding as 0 would be a
		// walk held to no standard at all, silently. The whole completeness
		// check would pass on any response shape.
		return 0, errors.New("esplora address stats: response carries no chain_stats.tx_count")
	}
	if *stats.ChainStats.TxCount < 0 {
		return 0, fmt.Errorf(
			"esplora address stats: negative confirmed count %d", *stats.ChainStats.TxCount)
	}
	return *stats.ChainStats.TxCount, nil
}

// BlockHashAt returns the block hash the INDEX has at one height.
//
// It is how this deployment finds out whether the address index it is asking
// about a signet address is a signet index. The failure it exists to catch is
// not exotic: NewEsploraDiscovery("") falls back to the public MAINNET
// endpoint, so a signet deployment that forgets to set the Esplora URL asks
// mainnet about a signet address, is told — correctly — that the address has no
// history, and marks the wallet history_sync_status='completed'. Every coin the
// address holds is then invisible, permanently, with no error anywhere and a
// green status page.
//
// A bare 404 is not distinguished from any other missing block here: at a
// height the node has already produced, an index that does not have it is not
// an index this lane can use either way.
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
	// The endpoint answers with the bare hash as text. The bound is generous
	// against a 64-character answer and is here so a proxy returning an HTML
	// error page with a 200 cannot be read into memory.
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<10))
	if err != nil {
		return "", fmt.Errorf("esplora block hash: read response: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}
