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
	"fiatless/pkg/httpclient"
)

// Far above any validated ledger's JSON; one past it is a broken node or proxy.
const maxLedgerResponseBytes = 256 << 20

// The scanner's named wait on a node whose answer is larger than this source reads.
const NodeResponseTooLarge = "xrpl_node_response_too_large"

// Shared, so wallet history names a ledger too large to read as it names an account_tx page.
var errResponseTooLarge = httpclient.ErrResponseTooLarge

// close_time counts from the Ripple epoch, 2000-01-01T00:00:00Z.
const rippleEpochOffset = 946684800

// Raw JSON-RPC, not xrpl-go: its client ignores ctx (a cancelled scan outlives its lease)
// and models expanded transactions as []any.
type Source struct {
	url    string
	client *http.Client
	clock  func() time.Time
	// maxLedgerResponseBytes; a test lowers it.
	maxResponseBytes int64
}

var _ scan.Source[Observation] = (*Source)(nil)

type SourceConfig struct {
	URL string
	// The deployment's rate-limited transport; nil is refused, not defaulted.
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
	return &Source{
		url: strings.TrimSpace(config.URL), client: config.Client, clock: clock,
		maxResponseBytes: maxLedgerResponseBytes,
	}, nil
}

// A validated ledger is final at once, so it is all three heads; never the closed ledger.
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

// rippled < 1.11 omits network_id; never read that as 0, which is Mainnet's id.
var ErrNetworkIDUnavailable = errors.New("XRPL node did not report a network_id")

// Not a genesis check: mainnet history below ledger 32570 is lost.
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
	bounded := &boundedReader{reader: response.Body, remaining: s.maxResponseBytes}
	if err := json.NewDecoder(bounded).Decode(&envelope); err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
				"XRPL node answered %s with more than %d MiB, far more than any validated ledger has held: the "+
					"node or a proxy in front of it is likely broken; point XRPL_NODE_URL at another node, and "+
					"report it if a healthy node answers the same: %w", method, s.maxResponseBytes>>20, err)}
		}
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	// rippled reports failures inside a 200; the status alone would read lgrNotFound as an empty ledger.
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

// Refuse, never truncate: a cut body decodes as malformed JSON and hides the reason.
type boundedReader struct {
	reader    io.Reader
	remaining int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errResponseTooLarge
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	read, err := b.reader.Read(p)
	b.remaining -= int64(read)
	return read, err
}

type serverInfoResult struct {
	Info struct {
		// A pointer: an omitted network_id would decode to 0, Mainnet's id.
		NetworkID    *uint32 `json:"network_id"`
		BuildVersion string  `json:"build_version"`
	} `json:"info"`
}

type ledgerResult struct {
	Ledger      ledgerBody   `json:"ledger"`
	LedgerHash  string       `json:"ledger_hash"`
	LedgerIndex *ledgerIndex `json:"ledger_index"`
	Validated   bool         `json:"validated"`
}

type ledgerBody struct {
	LedgerHash   string            `json:"ledger_hash"`
	LedgerIndex  ledgerIndex       `json:"ledger_index"`
	ParentHash   string            `json:"parent_hash"`
	CloseTime    int64             `json:"close_time"`
	Closed       bool              `json:"closed"`
	Transactions []json.RawMessage `json:"transactions"`
}

// rippled spells it two ways: a quoted string in the ledger object, a number in the result.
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

// v1 is flat with metaData, v2 nests tx_json with meta; guessing wrong decodes zeros, not an error.
type ledgerTransaction struct {
	Hash     string           `json:"hash"`
	TxJSON   *transactionBody `json:"tx_json"`
	Meta     json.RawMessage  `json:"meta"`
	MetaData json.RawMessage  `json:"metaData"`
	transactionBody
}

type transactionBody struct {
	// v2 nodes may repeat the hash inside tx_json; the outer Hash wins for v1.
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
	// A quoted drops integer on an AccountRoot, a {currency,issuer,value} object on a RippleState.
	Balance json.RawMessage `json:"Balance"`
	// issuer here is the side's own account; Balance.issuer is only the ACCOUNT_ONE placeholder.
	LowLimit  *issuedAmountJSON `json:"LowLimit"`
	HighLimit *issuedAmountJSON `json:"HighLimit"`
}

// Value stays a string all the way to the decoder; float64 would round it.
type issuedAmountJSON struct {
	Currency string `json:"currency"`
	Issuer   string `json:"issuer"`
	Value    string `json:"value"`
}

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

func dropsOf(raw json.RawMessage) *string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return &value
}

func issuedOf(raw json.RawMessage) *IssuedAmount {
	var value issuedAmountJSON
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	if value.Currency == "" || value.Value == "" {
		return nil
	}
	return &IssuedAmount{
		Currency: value.Currency, Issuer: value.Issuer, Value: value.Value,
	}
}
