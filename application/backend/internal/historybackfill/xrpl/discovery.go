package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Ledger indexes only: decoding account_tx's tx_json here would be a second derivation of the same money.
type NodeDiscovery struct {
	url    string
	client *http.Client
	// maximumValueBytes; a test lowers it.
	valueBytes int64
}

// A nil client is refused, not defaulted: the client carries the deployment's rate limit.
func NewNodeDiscovery(nodeURL string, client *http.Client) (*NodeDiscovery, error) {
	if strings.TrimSpace(nodeURL) == "" {
		return nil, errors.New("XRPL history discovery requires a JSON-RPC URL")
	}
	if client == nil {
		return nil, errors.New("XRPL history discovery requires a rate-limited HTTP client")
	}
	return &NodeDiscovery{url: strings.TrimSpace(nodeURL), client: client, valueBytes: maximumValueBytes}, nil
}

var ErrAccountRejected = errors.New("XRPL node rejected the account_tx request")

// XRPL ledger indexes are 32-bit.
var ErrLedgerIndexInvalid = errors.New("XRPL account_tx entry names no valid ledger index")

const (
	// The page is read a transaction at a time, so any page fits in memory: one transaction of 5200 metadata
	// entries, rippled's cap, is a few MB.
	maximumValueBytes = 64 << 20
	// rippled serves at most 400 a page and Clio 1000: past it the node is broken, not paging.
	maximumPageRows = 1000
)

type accountTxResult struct {
	Ledgers []int64
	Marker  json.RawMessage
	// The range the server ACTUALLY searched: rippled clamps the query to the ledgers it holds.
	LedgerIndexMin int64
	LedgerIndexMax int64
	Status         string
	// The code alone: the free-text error_message can quote a keyed path into stored errors and logs.
	Error string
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
	if err := d.call(ctx, "account_tx", params, func(stream *httpclient.JSONStream) error {
		return readAccountTx(stream, account, &result)
	}); err != nil {
		if errors.Is(err, httpclient.ErrResponseTooLarge) || errors.Is(err, httpclient.ErrTooManyRows) {
			return DiscoveryPage{}, fmt.Errorf("XRPL node answered account_tx for %s at limit %d with more than "+
				"any valid page holds: %w", account, limit, err)
		}
		return DiscoveryPage{}, err
	}
	if result.Error != "" || result.Status == "error" {
		err := fmt.Errorf("XRPL node rejected account_tx: %q", result.Error)
		// Only these refuse the request itself; lgrNotFound, noNetwork or a foreign marker may pass on retry.
		if result.Error == "actMalformed" || result.Error == "invalidParams" {
			return DiscoveryPage{}, fmt.Errorf("%w: %w", ErrAccountRejected, err)
		}
		return DiscoveryPage{}, err
	}
	return DiscoveryPage{
		Ledgers:     result.Ledgers,
		Marker:      result.Marker,
		SearchedMin: result.LedgerIndexMin,
		SearchedMax: result.LedgerIndexMax,
	}, nil
}

// Keeps each transaction's ledger index and nothing else of it.
func readAccountTx(stream *httpclient.JSONStream, account string, result *accountTxResult) error {
	if err := stream.Open('{'); err != nil {
		return err
	}
	return stream.Fields(func(key string) error {
		switch key {
		case "transactions":
			return stream.Array(func() error {
				if len(result.Ledgers) == maximumPageRows {
					// A read that failed after the last row also reads as one more.
					if _, err := stream.Token(); err != nil {
						return err
					}
					return fmt.Errorf("%w: more than %d", httpclient.ErrTooManyRows, maximumPageRows)
				}
				var entry accountTxEntry
				if err := stream.Decode(&entry); err != nil {
					return err
				}
				ledger := entry.ledger()
				if ledger == 0 || ledger > math.MaxUint32 {
					return fmt.Errorf("%w: entry %d for %s reports %d", ErrLedgerIndexInvalid, len(result.Ledgers), account, ledger)
				}
				result.Ledgers = append(result.Ledgers, int64(ledger))
				return nil
			})
		case "marker":
			return stream.Decode(&result.Marker)
		case "ledger_index_min":
			return stream.Decode(&result.LedgerIndexMin)
		case "ledger_index_max":
			return stream.Decode(&result.LedgerIndexMax)
		case "status":
			return stream.Decode(&result.Status)
		case "error":
			return stream.Decode(&result.Error)
		}
		return stream.Skip()
	})
}

func (d *NodeDiscovery) call(
	ctx context.Context, method string, params map[string]any, read func(*httpclient.JSONStream) error,
) error {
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
	// No transparent gzip: the value ceiling counts what crossed the wire, not what a few bytes inflate to.
	request.Header.Set("Accept-Encoding", "identity")

	response, err := httpclient.Do(d.client, request)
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
	stream := httpclient.NewJSONStream(response.Body, d.valueBytes)
	if err := stream.Open('{'); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	found := false
	if err := stream.Fields(func(key string) error {
		if key != "result" {
			return stream.Skip()
		}
		if found {
			return errors.New("a second result")
		}
		found = true
		return read(stream)
	}); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	if !found {
		return fmt.Errorf("XRPL %s response has no result", method)
	}
	return nil
}

var _ Discovery = (*NodeDiscovery)(nil)
