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

// NodeDiscovery answers "which ledgers has this account appeared in".
//
// It deliberately returns ledger INDEXES and nothing else. account_tx also
// returns tx_json and metaData, and using them would create a second derivation
// of the same money beside the canonical Decoder's — the one thing this split
// exists to prevent.
//
// It speaks rippled's JSON-RPC directly on the CALLER's context, for the reason
// internal/chainsync/xrpl/source.go documents at length: xrpl-go's rpc.Client
// builds its own context.Background() per attempt and sleeps between retries, so
// a cancelled import could not abort an in-flight call.
type NodeDiscovery struct {
	url    string
	client *http.Client
}

// NewNodeDiscovery refuses a nil client rather than defaulting one, for the
// reason chainsync's SourceConfig gives: an unlimited backfill against a shared
// public node gets the deployment banned, silently, at 3am.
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

// maximumResponseBytes bounds one account_tx body. It matches the Tronscan
// client's ceiling and is orders of magnitude above the largest page this
// adapter can ask for.
const maximumResponseBytes = 32 << 20

// accountTxResult is the `result` object of an account_tx response.
type accountTxResult struct {
	Transactions []accountTxEntry `json:"transactions"`
	// Marker is absent on the last page of a range.
	Marker json.RawMessage `json:"marker"`
	// LedgerIndexMin/Max are the range the server ACTUALLY searched, which is not
	// necessarily the range that was asked for: rippled clamps the query to the
	// ledgers it holds and reports the clamp here rather than failing. They are
	// the only completeness evidence this command offers, and reading them is the
	// difference between "the account has no older history" and "this node does
	// not have the older history" — two answers that are otherwise identical on
	// the wire and one of which silently marks a funded wallet synchronized.
	LedgerIndexMin int64  `json:"ledger_index_min"`
	LedgerIndexMax int64  `json:"ledger_index_max"`
	Status         string `json:"status"`
	Error          string `json:"error"`
	ErrorMessage   string `json:"error_message"`
}

// accountTxEntry is deliberately the smallest possible view of one transaction.
//
// api_version is not pinned, for the same reason chainsync's `ledger` call does
// not pin one — an older node rejects v2 and a newer default is v2, so pinning
// trades one unknown for another. Both layouts are read instead: v2 hoists
// ledger_index onto the entry, v1 leaves it inside `tx`.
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

// LedgersForAccount returns the ledgers of one page of an account's history and
// where the next page resumes.
//
// maxLedger is the caller's frozen boundary and is sent verbatim: this method
// never asks the node for its current validated ledger, which is what makes it
// impossible for the walk to chase the head.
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
		// Oldest first, so an interrupted walk leaves its unread pages at the NEW
		// end of the range and progress is always a true prefix of it.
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
		// These two are rippled refusing the request itself, and the request is
		// this deployment's own derived address: retrying re-asks the same
		// question. Everything else (lgrNotFound, noNetwork, a load-balanced
		// backend that did not issue the marker) may pass on another attempt.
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
			// A missing index would silently drop the transaction from the import
			// while the walk moved past it.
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
	// rippled reports command failures inside a 200 response, so the caller
	// inspects result.error itself; the status code alone would read a rejected
	// query as an empty but successful one.
	envelope := struct {
		Result json.RawMessage `json:"result"`
	}{}
	// Bounded, like every other provider read in this repository: a node or a
	// proxy in front of it can stream an arbitrarily large body, and decoding it
	// straight into memory turns one bad response into an OOM that takes the
	// whole process — live scanning included — down with it. 32 MiB is the same
	// ceiling the Tronscan client uses, and it is orders of magnitude above the
	// largest 400-entry account_tx page.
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
