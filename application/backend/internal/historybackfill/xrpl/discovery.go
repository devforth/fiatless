package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"fiatless/internal/historybackfill"
	"fiatless/pkg/httpclient"
)

// Ledger indexes only: decoding account_tx's tx_json here would be a second derivation of the same money.
type NodeDiscovery struct {
	url    string
	client *http.Client
	// maximumPageBytes and maximumLastPageBytes; a test lowers them.
	pageBytes, lastPageBytes int64
}

// A nil client is refused, not defaulted: the client carries the deployment's rate limit.
func NewNodeDiscovery(nodeURL string, client *http.Client) (*NodeDiscovery, error) {
	if strings.TrimSpace(nodeURL) == "" {
		return nil, errors.New("XRPL history discovery requires a JSON-RPC URL")
	}
	if client == nil {
		return nil, errors.New("XRPL history discovery requires a rate-limited HTTP client")
	}
	return &NodeDiscovery{url: strings.TrimSpace(nodeURL), client: client,
		pageBytes: maximumPageBytes, lastPageBytes: maximumLastPageBytes}, nil
}

var ErrAccountRejected = errors.New("XRPL node rejected the account_tx request")

const (
	// A page past this is asked again at half the limit.
	maximumPageBytes = 32 << 20
	// At limit 1, which a non-admin rippled still serves as 10 transactions of up to 5200 metadata entries each.
	maximumLastPageBytes = 256 << 20
)

type accountTxResult struct {
	Transactions []accountTxEntry `json:"transactions"`
	Marker       json.RawMessage  `json:"marker"`
	// The range the server ACTUALLY searched: rippled clamps the query to the ledgers it holds.
	LedgerIndexMin int64  `json:"ledger_index_min"`
	LedgerIndexMax int64  `json:"ledger_index_max"`
	Status         string `json:"status"`
	Error          string `json:"error"`
	ErrorMessage   string `json:"error_message"`
}

// Both api_version layouts: v2 hoists ledger_index onto the entry, v1 leaves it inside tx.
type accountTxEntry struct {
	LedgerIndex uint64 `json:"ledger_index"`
	Tx          *struct {
		LedgerIndex uint64 `json:"ledger_index"`
	} `json:"tx"`
}

func (e accountTxEntry) ledger() uint64 {
	if e.LedgerIndex != 0 {
		return e.LedgerIndex
	}
	if e.Tx != nil {
		return e.Tx.LedgerIndex
	}
	return 0
}

// maxLedger is sent verbatim: the walk never asks for the current validated ledger.
func (d *NodeDiscovery) LedgersForAccount(
	ctx context.Context,
	account string,
	minLedger, maxLedger int64,
	marker json.RawMessage,
	limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("XRPL history discovery is not composed")
	}
	if strings.TrimSpace(account) == "" {
		return DiscoveryPage{}, errors.New("XRPL history discovery requires an account")
	}
	if limit <= 0 {
		return DiscoveryPage{}, errors.New("XRPL history discovery requires a positive page size")
	}
	if maxLedger <= 0 {
		return DiscoveryPage{}, fmt.Errorf(
			"XRPL history discovery ceiling %d is not a ledger index", maxLedger)
	}
	for {
		bound := d.pageBytes
		if limit == 1 {
			bound = d.lastPageBytes
		}
		page, err := d.ledgersForAccount(ctx, account, minLedger, maxLedger, marker, limit, bound)
		if limit == 1 || !errors.Is(err, httpclient.ErrResponseTooLarge) {
			return page, err
		}
		// A marker is a position, so the same page at half the limit resumes where this one would have.
		limit /= 2
	}
}

func (d *NodeDiscovery) ledgersForAccount(
	ctx context.Context,
	account string,
	minLedger, maxLedger int64,
	marker json.RawMessage,
	limit int,
	bound int64,
) (DiscoveryPage, error) {
	params := map[string]any{
		"account":          account,
		"ledger_index_min": minLedger,
		"ledger_index_max": maxLedger,
		"limit":            limit,
		// Oldest first, so progress is always a true prefix of the range.
		"forward": true,
		"binary":  false,
	}
	if len(marker) > 0 {
		params["marker"] = marker
	}

	var result accountTxResult
	if err := d.call(ctx, "account_tx", params, bound, &result); err != nil {
		if errors.Is(err, httpclient.ErrResponseTooLarge) {
			return DiscoveryPage{}, fmt.Errorf("XRPL node answered account_tx for %s at limit %d with more than %d "+
				"MiB: %w", account, limit, bound>>20, err)
		}
		return DiscoveryPage{}, err
	}
	if result.Error != "" || result.Status == "error" {
		err := fmt.Errorf("XRPL node rejected account_tx: %s %s", result.Error, result.ErrorMessage)
		// Only these refuse the request itself; lgrNotFound, noNetwork or a foreign marker may pass on retry.
		if result.Error == "actMalformed" || result.Error == "invalidParams" {
			return DiscoveryPage{}, fmt.Errorf("%w: %w", ErrAccountRejected, err)
		}
		return DiscoveryPage{}, err
	}
	page := DiscoveryPage{
		Ledgers:     make([]int64, 0, len(result.Transactions)),
		Marker:      result.Marker,
		SearchedMin: result.LedgerIndexMin,
		SearchedMax: result.LedgerIndexMax,
	}
	for index, entry := range result.Transactions {
		ledger := entry.ledger()
		if ledger == 0 {
			return DiscoveryPage{}, fmt.Errorf(
				"XRPL account_tx entry %d for %s reports no ledger index", index, account)
		}
		page.Ledgers = append(page.Ledgers, int64(ledger))
	}
	return page, nil
}

func (d *NodeDiscovery) call(ctx context.Context, method string, params map[string]any, bound int64, out any) error {
	body, err := json.Marshal(map[string]any{
		"method": method,
		"params": []any{params},
	})
	if err != nil {
		return fmt.Errorf("encode XRPL %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build XRPL %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := d.client.Do(request)
	if err != nil {
		return fmt.Errorf("call XRPL %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return &historybackfill.StatusError{
			Code: response.StatusCode,
			Err:  fmt.Errorf("XRPL node returned HTTP %d for %s", response.StatusCode, method),
		}
	}
	// rippled reports command failures inside a 200 response; the caller inspects result.error.
	envelope := struct {
		Result json.RawMessage `json:"result"`
	}{}
	payload, err := httpclient.ReadBody(response.Body, bound)
	if err != nil {
		return fmt.Errorf("read XRPL %s response: %w", method, err)
	}
	if err := json.NewDecoder(bytes.NewReader(payload)).Decode(&envelope); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	if len(envelope.Result) == 0 {
		return fmt.Errorf("XRPL %s response has no result", method)
	}
	if err := json.Unmarshal(envelope.Result, out); err != nil {
		return fmt.Errorf("decode XRPL %s result: %w", method, err)
	}
	return nil
}

var _ Discovery = (*NodeDiscovery)(nil)
