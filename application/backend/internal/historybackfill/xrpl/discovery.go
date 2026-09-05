package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"fiatless/internal/historybackfill"
)

// NodeDiscovery answers "which ledgers has this account appeared in", and
// returns ledger indexes only: decoding account_tx's tx_json here would be a
// second derivation of the same money. It speaks JSON-RPC directly on the
// caller's context; see chainsync/xrpl.Source.
type NodeDiscovery struct {
	url    string
	client *http.Client
}

// NewNodeDiscovery refuses a nil client rather than defaulting one: the client
// carries the deployment's rate limit.
func NewNodeDiscovery(nodeURL string, client *http.Client) (*NodeDiscovery, error) {
	if strings.TrimSpace(nodeURL) == "" {
		return nil, errors.New("XRPL history discovery requires a JSON-RPC URL")
	}
	if client == nil {
		return nil, errors.New("XRPL history discovery requires a rate-limited HTTP client")
	}
	return &NodeDiscovery{url: strings.TrimSpace(nodeURL), client: client}, nil
}

// ErrAccountRejected marks rippled refusing the account_tx request itself.
var ErrAccountRejected = errors.New("XRPL node rejected the account_tx request")

// maximumResponseBytes bounds one account_tx body.
const maximumResponseBytes = 32 << 20

// accountTxResult is the `result` object of an account_tx response.
type accountTxResult struct {
	Transactions []accountTxEntry `json:"transactions"`
	// Marker is absent on the last page of a range.
	Marker json.RawMessage `json:"marker"`
	// LedgerIndexMin/Max are the range the server ACTUALLY searched: rippled
	// clamps the query to the ledgers it holds rather than failing.
	LedgerIndexMin int64  `json:"ledger_index_min"`
	LedgerIndexMax int64  `json:"ledger_index_max"`
	Status         string `json:"status"`
	Error          string `json:"error"`
	ErrorMessage   string `json:"error_message"`
}

// accountTxEntry is the smallest view of one transaction, in both api_version
// layouts: v2 hoists ledger_index onto the entry, v1 leaves it inside `tx`.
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

// LedgersForAccount returns the ledgers of one page of an account's history
// and where the next page resumes. maxLedger is sent verbatim; the walk never
// asks for the current validated ledger.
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
	if err := d.call(ctx, "account_tx", params, &result); err != nil {
		return DiscoveryPage{}, err
	}
	if result.Error != "" || result.Status == "error" {
		err := fmt.Errorf("XRPL node rejected account_tx: %s %s", result.Error, result.ErrorMessage)
		// rippled refusing the request itself; everything else (lgrNotFound,
		// noNetwork, a backend that did not issue the marker) may pass on retry.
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

// call issues one rippled JSON-RPC command on the CALLER's context.
func (d *NodeDiscovery) call(ctx context.Context, method string, params map[string]any, out any) error {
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
	// rippled reports command failures inside a 200 response; the caller
	// inspects result.error itself.
	envelope := struct {
		Result json.RawMessage `json:"result"`
	}{}
	if err := json.NewDecoder(io.LimitReader(response.Body, maximumResponseBytes)).
		Decode(&envelope); err != nil {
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
