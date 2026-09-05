package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"
)

// maxLedgerResponseBytes bounds one rippled response; a full ledger is a few
// megabytes.
const maxLedgerResponseBytes = 32 << 20

// rippleEpochOffset converts the Ripple epoch (2000-01-01T00:00:00Z), which
// close_time is reported in, to Unix seconds.
const rippleEpochOffset = 946684800

// Source reads validated ledgers from a rippled JSON-RPC endpoint and converts
// them into the pure decoder's observations. It speaks JSON-RPC directly
// because xrpl-go's client ignores the caller's context (its own
// context.Background() and sleeps across retries, which keeps a lease alive
// after a cancelled scan) and models expanded transactions as []any.
type Source struct {
	url    string
	client *http.Client
	clock  func() time.Time
}

var _ scan.Source[Observation] = (*Source)(nil)

type SourceConfig struct {
	// URL is the rippled JSON-RPC endpoint.
	URL string
	// Client should carry the deployment's rate-limited transport; nil is
	// refused rather than defaulted.
	Client *http.Client
	Clock  func() time.Time
}

func NewSource(config SourceConfig) (*Source, error) {
	if strings.TrimSpace(config.URL) == "" {
		return nil, errors.New("XRPL JSON-RPC URL is required")
	}
	if config.Client == nil {
		return nil, errors.New("XRPL HTTP client is required")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Source{url: strings.TrimSpace(config.URL), client: config.Client, clock: clock}, nil
}

// Heads reports the validated ledger as all three heads: a validated ledger is
// final immediately. Not the closed ledger, which Block refuses to serve.
func (s *Source) Heads(ctx context.Context) (scan.Heads, error) {
	result, err := s.ledger(ctx, map[string]any{"ledger_index": "validated"})
	if err != nil {
		return scan.Heads{}, err
	}
	header, err := headerOf(result)
	if err != nil {
		return scan.Heads{}, err
	}
	observed := scan.Head{Position: header.Position, Hash: header.Hash}
	safe, finalized := observed, observed
	return scan.Heads{
		Observed:   observed,
		Safe:       &safe,
		Finalized:  &finalized,
		ObservedAt: s.clock().UTC(),
	}, nil
}

func (s *Source) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	result, err := s.ledger(ctx, map[string]any{"ledger_index": position})
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return s.headerAt(result, position)
}

// Block returns a complete observation set for one validated ledger or fails:
// a ledger whose transactions cannot all be read must not be committed.
func (s *Source) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[Observation], error) {
	result, err := s.ledger(ctx, map[string]any{
		"ledger_index": position,
		"transactions": true,
		"expand":       true,
	})
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	header, err := s.headerAt(result, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	observations, err := observationsOf(header, result.Ledger.Transactions)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	return scan.BlockEnvelope[Observation]{
		Position:     header.Position,
		Hash:         header.Hash,
		ParentHash:   header.ParentHash,
		BlockTime:    header.BlockTime,
		Observations: observations,
	}, nil
}

func (s *Source) headerAt(result ledgerResult, position uint64) (scan.BlockHeader, error) {
	header, err := headerOf(result)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	if header.Position != position {
		return scan.BlockHeader{}, fmt.Errorf(
			"XRPL node returned ledger %d for position %d", header.Position, position)
	}
	return header, nil
}

func (s *Source) ledger(ctx context.Context, params map[string]any) (ledgerResult, error) {
	var result ledgerResult
	if err := s.call(ctx, "ledger", params, &result); err != nil {
		return ledgerResult{}, err
	}
	return result, nil
}

// ErrNetworkIDUnavailable means the node's `server_info` carried no network_id
// (rippled before 1.11). It must never collapse into "network 0": zero is
// Mainnet's id, so an old node would silently pass a mainnet check.
var ErrNetworkIDUnavailable = errors.New("XRPL node did not report a network_id")

// NetworkID asks the node which network it serves: 0 Mainnet, 1 Testnet,
// 2 Devnet, the same ordinals as this deployment's CAIP-2 references. There is
// no genesis ledger to ask for instead: mainnet history below 32570 is lost.
func (s *Source) NetworkID(ctx context.Context) (uint32, error) {
	var result serverInfoResult
	if err := s.call(ctx, "server_info", map[string]any{}, &result); err != nil {
		return 0, err
	}
	if result.Info.NetworkID == nil {
		return 0, fmt.Errorf("%w (node build %q): rippled 1.11 or newer is required",
			ErrNetworkIDUnavailable, result.Info.BuildVersion)
	}
	return *result.Info.NetworkID, nil
}

// call issues one rippled JSON-RPC command and decodes its `result` object.
// api_version is not sent: the parser accepts both layouts.
func (s *Source) call(ctx context.Context, method string, params map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{
		"method": method,
		"params": []any{params},
	})
	if err != nil {
		return fmt.Errorf("encode XRPL %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build XRPL %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("read XRPL %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("XRPL node returned HTTP %d", response.StatusCode)
	}

	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxLedgerResponseBytes)).
		Decode(&envelope); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	// rippled reports command failures inside a 200 response, so the status code
	// alone would read lgrNotFound as an empty but successful ledger.
	var status struct {
		Status       string `json:"status"`
		Error        string `json:"error"`
		ErrorMessage string `json:"error_message"`
	}
	if err := json.Unmarshal(envelope.Result, &status); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	if status.Error != "" || status.Status == "error" {
		return fmt.Errorf("XRPL node rejected the %s request: %s %s",
			method, status.Error, status.ErrorMessage)
	}
	return json.Unmarshal(envelope.Result, out)
}

// serverInfoResult is the sliver of `server_info` this package reads.
type serverInfoResult struct {
	Info struct {
		// A pointer: an omitted network_id would decode to 0, Mainnet's id.
		NetworkID *uint32 `json:"network_id"`
		// BuildVersion names the offending node in the error.
		BuildVersion string `json:"build_version"`
	} `json:"info"`
}

// ledgerResult is the `result` object of a rippled ledger response.
type ledgerResult struct {
	Ledger      ledgerBody   `json:"ledger"`
	LedgerHash  string       `json:"ledger_hash"`
	LedgerIndex *ledgerIndex `json:"ledger_index"`
	Validated   bool         `json:"validated"`
}

type ledgerBody struct {
	LedgerHash  string      `json:"ledger_hash"`
	LedgerIndex ledgerIndex `json:"ledger_index"`
	ParentHash  string      `json:"parent_hash"`
	CloseTime   int64       `json:"close_time"`
	Closed      bool        `json:"closed"`
	// Transactions is raw: each element is an expanded object or a bare hash.
	Transactions []json.RawMessage `json:"transactions"`
}

// ledgerIndex accepts rippled's two spellings: a quoted string in the ledger
// object, a number in the enclosing result.
type ledgerIndex uint64

func (l *ledgerIndex) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return fmt.Errorf("XRPL ledger index %q is not an unsigned integer", text)
	}
	*l = ledgerIndex(value)
	return nil
}

func headerOf(result ledgerResult) (scan.BlockHeader, error) {
	// An unvalidated ledger may still be replaced, and XRPL gives the scanner no
	// reorg path to take it back out.
	if !result.Validated {
		return scan.BlockHeader{}, errors.New("XRPL ledger is not validated")
	}
	if !result.Ledger.Closed {
		return scan.BlockHeader{}, errors.New("XRPL ledger is not closed")
	}

	hash := result.LedgerHash
	if hash == "" {
		hash = result.Ledger.LedgerHash
	}
	ledgerHash, err := normalizeHash("ledger hash", hash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	parentHash, err := normalizeHash("parent ledger hash", result.Ledger.ParentHash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	position := uint64(result.Ledger.LedgerIndex)
	if position == 0 && result.LedgerIndex != nil {
		position = uint64(*result.LedgerIndex)
	}
	if position == 0 {
		return scan.BlockHeader{}, errors.New("XRPL ledger has no index")
	}
	return scan.BlockHeader{
		Position:   position,
		Hash:       ledgerHash,
		ParentHash: parentHash,
		BlockTime:  time.Unix(result.Ledger.CloseTime+rippleEpochOffset, 0).UTC(),
	}, nil
}

// ledgerTransaction is one element of a ledger's expanded transactions array,
// in either api_version spelling; guessing wrong would yield a zero-valued
// struct, not an error:
//
//	v1: {"Account":..., "Fee":..., "hash":..., "metaData":{...}}
//	v2: {"tx_json":{"Account":..., "Fee":...}, "hash":..., "meta":{...}}
type ledgerTransaction struct {
	Hash   string           `json:"hash"`
	TxJSON *transactionBody `json:"tx_json"`
	// Meta and MetaData are the same object under the two API versions.
	Meta     json.RawMessage `json:"meta"`
	MetaData json.RawMessage `json:"metaData"`
	transactionBody
}

type transactionBody struct {
	// Hash covers v2 nodes that repeat the hash inside tx_json; the envelope's
	// outer Hash shadows it for the v1 layout.
	Hash            string  `json:"hash"`
	Account         string  `json:"Account"`
	Destination     *string `json:"Destination"`
	DestinationTag  *uint32 `json:"DestinationTag"`
	TransactionType string  `json:"TransactionType"`
	Fee             string  `json:"Fee"`
}

type transactionMeta struct {
	TransactionIndex  uint64             `json:"TransactionIndex"`
	TransactionResult string             `json:"TransactionResult"`
	AffectedNodes     []metaAffectedNode `json:"AffectedNodes"`
}

type metaAffectedNode struct {
	CreatedNode  *metaNode `json:"CreatedNode"`
	ModifiedNode *metaNode `json:"ModifiedNode"`
	DeletedNode  *metaNode `json:"DeletedNode"`
}

type metaNode struct {
	LedgerEntryType string      `json:"LedgerEntryType"`
	NewFields       *metaFields `json:"NewFields"`
	FinalFields     *metaFields `json:"FinalFields"`
	PreviousFields  *metaFields `json:"PreviousFields"`
}

type metaFields struct {
	Account string `json:"Account"`
	// Balance is raw: a quoted drops integer on an AccountRoot, a
	// {currency,issuer,value} object on a RippleState.
	Balance json.RawMessage `json:"Balance"`
	// LowLimit/HighLimit `issuer` is the SIDE'S OWN account, the only place the
	// entry records its two sides; Balance.issuer is the ACCOUNT_ONE placeholder.
	LowLimit  *issuedAmountJSON `json:"LowLimit"`
	HighLimit *issuedAmountJSON `json:"HighLimit"`
}

// issuedAmountJSON is rippled's {currency, issuer, value} object. Value stays
// a string all the way to the decoder; float64 would round it.
type issuedAmountJSON struct {
	Currency string `json:"currency"`
	Issuer   string `json:"issuer"`
	Value    string `json:"value"`
}

// observationsOf converts one ledger's expanded transactions into observations,
// ordered by the metadata's TransactionIndex.
func observationsOf(header scan.BlockHeader, entries []json.RawMessage) ([]Observation, error) {
	observations := make([]Observation, 0, len(entries))
	seen := make(map[uint64]struct{}, len(entries))

	for index, entry := range entries {
		trimmed := bytes.TrimSpace(entry)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			// A bare hash string means the node ignored expand=true.
			return nil, fmt.Errorf(
				"XRPL ledger %d transaction %d is not expanded", header.Position, index)
		}
		var decoded ledgerTransaction
		if err := json.Unmarshal(trimmed, &decoded); err != nil {
			return nil, fmt.Errorf(
				"decode XRPL ledger %d transaction %d: %w", header.Position, index, err)
		}

		body := decoded.transactionBody
		if decoded.TxJSON != nil {
			body = *decoded.TxJSON
		}
		hash := decoded.Hash
		if hash == "" {
			hash = body.Hash
		}
		if strings.TrimSpace(hash) == "" {
			return nil, fmt.Errorf(
				"XRPL ledger %d transaction %d has no hash", header.Position, index)
		}

		rawMeta := decoded.Meta
		if len(rawMeta) == 0 {
			rawMeta = decoded.MetaData
		}
		if len(rawMeta) == 0 {
			// Without metadata the transaction would decode as a fee-only burn.
			return nil, fmt.Errorf(
				"XRPL transaction %s in ledger %d has no metadata", hash, header.Position)
		}
		var meta transactionMeta
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			return nil, fmt.Errorf("decode XRPL transaction %s metadata: %w", hash, err)
		}
		if strings.TrimSpace(meta.TransactionResult) == "" {
			return nil, fmt.Errorf("XRPL transaction %s metadata has no result", hash)
		}
		if _, duplicate := seen[meta.TransactionIndex]; duplicate {
			return nil, fmt.Errorf(
				"XRPL ledger %d reports transaction index %d twice",
				header.Position, meta.TransactionIndex)
		}
		seen[meta.TransactionIndex] = struct{}{}

		observations = append(observations, Observation{
			TxHash:            hash,
			LedgerHash:        header.Hash,
			LedgerIndex:       header.Position,
			TransactionIndex:  meta.TransactionIndex,
			Account:           body.Account,
			Destination:       body.Destination,
			DestinationTag:    body.DestinationTag,
			TransactionType:   body.TransactionType,
			FeeDrops:          body.Fee,
			TransactionResult: meta.TransactionResult,
			AffectedNodes:     affectedNodesOf(meta.AffectedNodes),
		})
	}

	// The array is in SHAMap order; the canonical position is TransactionIndex.
	sort.Slice(observations, func(i, j int) bool {
		return observations[i].TransactionIndex < observations[j].TransactionIndex
	})
	return observations, nil
}

func affectedNodesOf(nodes []metaAffectedNode) []AffectedNode {
	converted := make([]AffectedNode, 0, len(nodes))
	for _, node := range nodes {
		switch {
		case node.CreatedNode != nil:
			converted = append(converted, affectedNodeOf(node.CreatedNode, true))
		case node.ModifiedNode != nil:
			converted = append(converted, affectedNodeOf(node.ModifiedNode, false))
		case node.DeletedNode != nil:
			converted = append(converted, affectedNodeOf(node.DeletedNode, false))
		}
	}
	return converted
}

func affectedNodeOf(node *metaNode, created bool) AffectedNode {
	converted := AffectedNode{EntryType: node.LedgerEntryType, Created: created}
	fields := node.NewFields
	if fields == nil {
		fields = node.FinalFields
	}
	if fields != nil {
		converted.Account = fields.Account
		converted.Balance = dropsOf(fields.Balance)
		converted.IssuedBalance = issuedOf(fields.Balance)
		// The sides never change, so they are on the current fields only.
		if fields.LowLimit != nil {
			converted.LowAccount = fields.LowLimit.Issuer
		}
		if fields.HighLimit != nil {
			converted.HighAccount = fields.HighLimit.Issuer
		}
	}
	if node.PreviousFields != nil {
		converted.PreviousBalance = dropsOf(node.PreviousFields.Balance)
		converted.PreviousIssuedBalance = issuedOf(node.PreviousFields.Balance)
	}
	return converted
}

// dropsOf returns the XRP drops string of a Balance field, or nil when the
// field is absent or is an issued-currency object rather than XRP.
func dropsOf(raw json.RawMessage) *string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return &value
}

// issuedOf returns the issued-currency Balance object, or nil when the field is
// absent or is a plain drops string; dropsOf and issuedOf are exclusive by
// JSON type.
func issuedOf(raw json.RawMessage) *IssuedAmount {
	var value issuedAmountJSON
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	if value.Currency == "" || value.Value == "" {
		// A Balance object with neither is not an amount.
		return nil
	}
	return &IssuedAmount{
		Currency: value.Currency, Issuer: value.Issuer, Value: value.Value,
	}
}
