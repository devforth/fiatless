package xrpl

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Far above any ledger header's or server_info's JSON; one past it is a broken node or proxy.
const maxLedgerResponseBytes = 1 << 20

// A transaction at rippled's metadata cap (kOversizeMetaDataCap, 5,200 nodes) renders in tens of MB.
const maxTransactionBytes = 64 << 20

// Fee escalation prices a ledger of this many transactions far out of reach; past it the answer is no ledger.
const maxLedgerTransactions = 1_000_000

// rippled caps an applied transaction's metadata at 5,200 entries and a tec cleanup removes at most 1,000 more
// offers; four times the cap is no transaction's.
const maxReadAffectedNodes = 4 * 5200

var errTooManyAffectedNodes = errors.New("more affected ledger entries than any transaction's metadata holds")

// The scanner's named wait on a node whose answer is larger than this source reads.
const NodeResponseTooLarge = "xrpl_node_response_too_large"

// The scanner's named wait on a ledger answer that is not the whole ledger: an absence proof reads every ledger whole.
const NodeLedgerIncomplete = "xrpl_node_ledger_incomplete"

// The scanner's refusal of a ledger holding more decoded transactions and effects than its foreground read keeps.
const LedgerTooLarge = "xrpl_ledger_too_large"

// What the foreground read keeps, in the scanner's weight (a kept transaction plus its effects): 200 transactions at
// rippled's metadata cap weigh 347,200 (FIATLESS_XRPL_PROTOCOL_MAX=1), past what fee escalation lets one ledger close.
const ledgerWeightBudget = 400_000

// The empty transaction tree's root: rippled names it for a ledger of no transactions, and only for one.
var emptyTransactionTree = strings.Repeat("0", 64)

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
	// maxLedgerResponseBytes, maxTransactionBytes and maxLedgerTransactions; a test lowers them.
	maxResponseBytes    int64
	maxTransactionBytes int64
	maxTransactions     int
}

var _ scan.Source[Observation] = (*Source)(nil)

type SourceConfig struct {
	URL string
	// The deployment's rate-limited transport; nil is refused, not defaulted.
	Client *http.Client
	Clock  func() time.Time
}

// The scanner keeps a ledger's decoded transactions until it ends; past this weight it refuses the ledger by name.
func (s *Source) ForegroundBudget() (weight int, refusal string) {
	return ledgerWeightBudget, LedgerTooLarge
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
		maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
		maxTransactions: maxLedgerTransactions,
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
	return headerAt(result, position)
}

// Each transaction is decoded as it arrives, so a ledger of any size is read; the node lists them in
// SHAMap order, and TransactionIndex is the position.
func (s *Source) Block(ctx context.Context, position uint64, visit func(Observation) error) (scan.BlockHeader, error) {
	body, err := s.post(ctx, "ledger", map[string]any{
		"ledger_index": position,
		"transactions": true,
		"expand":       true,
	})
	if err != nil {
		return scan.BlockHeader{}, err
	}
	defer func() { _ = body.Close() }()
	return s.readLedger(body, position, visit)
}

// rippled sorts an object's keys, so the ledger's hash precedes its transactions and the result's
// validated flag follows them.
func (s *Source) readLedger(body io.Reader, position uint64, visit func(Observation) error) (scan.BlockHeader, error) {
	stream := httpclient.NewJSONStream(body, s.maxTransactionBytes)
	var result ledgerResult
	var status nodeStatus
	var header *scan.BlockHeader
	count, lists := 0, 0
	var highest uint64
	seen := map[uint64]struct{}{}
	readTransaction := func() error {
		if count == s.maxTransactions {
			return tooLarge(position, fmt.Errorf("more than %d transactions", s.maxTransactions))
		}
		count++
		var decoded ledgerTransaction
		err := stream.Decode(&decoded)
		var mistyped *json.UnmarshalTypeError
		switch {
		case errors.As(err, &mistyped) && mistyped.Value == "string" && mistyped.Field == "":
			// A bare hash string means the node ignored expand=true.
			return fmt.Errorf("XRPL ledger %d transaction %d is not expanded", position, count-1)
		case errors.Is(err, errTooManyAffectedNodes):
			return tooLarge(position, fmt.Errorf("transaction %d with %w", count-1, err))
		case err != nil:
			return fmt.Errorf("decode XRPL ledger %d transaction %d: %w", position, count-1, err)
		}
		observation, err := observationOf(*header, count-1, decoded)
		if err != nil {
			return err
		}
		if _, duplicate := seen[observation.TransactionIndex]; duplicate {
			return incomplete(position, fmt.Sprintf("reports transaction index %d twice", observation.TransactionIndex))
		}
		seen[observation.TransactionIndex] = struct{}{}
		highest = max(highest, observation.TransactionIndex)
		return visit(observation)
	}
	err := readResult(stream, func(key string) error {
		switch key {
		case "ledger":
			if err := stream.Open('{'); err != nil {
				return err
			}
			return stream.Fields(func(key string) error {
				if key != "transactions" {
					return result.Ledger.read(stream, key)
				}
				// One list, [] for a ledger of none: a null or second one is not the ledger.
				if lists++; lists > 1 {
					return incomplete(position, "lists its transactions twice")
				}
				hash, err := normalizeHash("ledger hash", result.Ledger.LedgerHash)
				if err != nil {
					return fmt.Errorf("XRPL node listed ledger %d's transactions before its hash: %w", position, err)
				}
				header = &scan.BlockHeader{Position: position, Hash: hash}
				token, err := stream.Token()
				if err != nil {
					return err
				}
				if token != json.Delim('[') {
					return incomplete(position, fmt.Sprintf("lists its transactions as %v, not a list", token))
				}
				return stream.Elements(readTransaction)
			})
		case "ledger_hash":
			return stream.Decode(&result.LedgerHash)
		case "ledger_index":
			return stream.Decode(&result.LedgerIndex)
		case "validated":
			return stream.Decode(&result.Validated)
		}
		return status.read(stream, key)
	})
	var named *scan.ReadFailure
	switch {
	case errors.Is(err, httpclient.ErrElementTooLarge):
		return scan.BlockHeader{}, tooLarge(position, fmt.Errorf("%w, %d transactions in", err, count))
	case errors.As(err, &named):
		return scan.BlockHeader{}, err
	case err != nil:
		return scan.BlockHeader{}, fmt.Errorf("read XRPL ledger %d: %w", position, err)
	}
	if err := status.refused("ledger"); err != nil {
		return scan.BlockHeader{}, err
	}
	read, err := headerAt(result, position)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	if header == nil {
		return scan.BlockHeader{}, incomplete(position, "came without its transactions")
	}
	// The indexes are distinct, so the highest names a gap; a list missing only its last is caught at payout signing.
	if count > 0 && highest != uint64(count-1) {
		return scan.BlockHeader{}, incomplete(position, fmt.Sprintf(
			"lists %d transactions, but not each TransactionIndex from 0 to %d", count, count-1))
	}
	tree := result.Ledger.TransactionHash
	if raw, err := hex.DecodeString(tree); err != nil || len(raw) != 32 {
		return scan.BlockHeader{}, incomplete(position, "names no transaction tree")
	}
	if (count == 0) != (tree == emptyTransactionTree) {
		return scan.BlockHeader{}, incomplete(position, fmt.Sprintf(
			"lists %d transactions under the transaction tree %s", count, tree))
	}
	if read.Hash != header.Hash {
		return scan.BlockHeader{}, fmt.Errorf("XRPL node named ledger %d both %s and %s", position, read.Hash, header.Hash)
	}
	return read, nil
}

func tooLarge(position uint64, err error) error {
	return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
		"read XRPL ledger %d: the answer holds %w, more than any validated ledger or transaction does, so the node "+
			"or a proxy in front of it is broken; point XRPL_NODE_URL at another node, and report it if a healthy "+
			"node answers the same", position, err)}
}

func incomplete(position uint64, what string) error {
	return &scan.ReadFailure{Reason: NodeLedgerIncomplete, Err: fmt.Errorf(
		"read XRPL ledger %d: the node's answer %s, where rippled lists a validated ledger's transactions once each, "+
			"indexed from 0, under its transaction_hash (all zeros only for a ledger of none), so the node or a proxy "+
			"in front of it is broken; point XRPL_NODE_URL at another node", position, what)}
}

func headerAt(result ledgerResult, position uint64) (scan.BlockHeader, error) {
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

// rippled names network_id only when rippled.cfg sets [network_id]; never read its absence as 0, which is Mainnet's id.
var ErrNetworkIDUnavailable = errors.New("XRPL node did not report a network_id")

// Not a genesis check: mainnet history below ledger 32570 is lost.
func (s *Source) NetworkID(ctx context.Context) (uint32, error) {
	var result serverInfoResult
	if err := s.call(ctx, "server_info", map[string]any{}, &result); err != nil {
		return 0, err
	}
	if result.Info.NetworkID == nil {
		return 0, fmt.Errorf("%w: rippled names its network only when rippled.cfg sets [network_id]; set it to main "+
			"or testnet, the network the node follows, and restart the node", ErrNetworkIDUnavailable)
	}
	return *result.Info.NetworkID, nil
}

// post issues one rippled JSON-RPC command and hands back its answer unread.
// api_version is not sent: the parser accepts both layouts.
func (s *Source) post(ctx context.Context, method string, params map[string]any) (io.ReadCloser, error) {
	body, err := json.Marshal(map[string]any{
		"method": method,
		"params": []any{params},
	})
	if err != nil {
		return nil, fmt.Errorf("encode XRPL %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build XRPL %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")
	// No transparent gzip: the ceilings count what crossed the wire, not what a few bytes inflate to.
	request.Header.Set("Accept-Encoding", "identity")

	response, err := httpclient.Do(s.client, request)
	if err != nil {
		return nil, fmt.Errorf("read XRPL %s: %w", method, err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("XRPL node returned HTTP %d", response.StatusCode)
	}
	return response.Body, nil
}

// call decodes one command's small answer whole.
func (s *Source) call(ctx context.Context, method string, params map[string]any, out any) error {
	body, err := s.post(ctx, method, params)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	bounded := &boundedReader{reader: body, remaining: s.maxResponseBytes}
	if err := json.NewDecoder(bounded).Decode(&envelope); err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
				"XRPL node answered %s with more than %d MiB, far more than any validated ledger has held: the "+
					"node or a proxy in front of it is likely broken; point XRPL_NODE_URL at another node, and "+
					"report it if a healthy node answers the same: %w", method, s.maxResponseBytes>>20, err)}
		}
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	var status nodeStatus
	if err := json.Unmarshal(envelope.Result, &status); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	if err := status.refused(method); err != nil {
		return err
	}
	return json.Unmarshal(envelope.Result, out)
}

// Calls the visitor with each key of the answer's result object; other top-level keys are skipped.
func readResult(stream *httpclient.JSONStream, field func(key string) error) error {
	if err := stream.Open('{'); err != nil {
		return err
	}
	found := false
	err := stream.Fields(func(key string) error {
		if key != "result" {
			return stream.Skip()
		}
		found = true
		if err := stream.Open('{'); err != nil {
			return err
		}
		return stream.Fields(field)
	})
	if err == nil && !found {
		err = errors.New("the answer has no result")
	}
	return err
}

// rippled reports failures inside a 200; the status alone would read lgrNotFound as an empty ledger. Its free-text
// error_message is never read: it can quote a keyed path into stored errors and logs.
type nodeStatus struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

func (n *nodeStatus) read(stream *httpclient.JSONStream, key string) error {
	switch key {
	case "status":
		return stream.Decode(&n.Status)
	case "error":
		return stream.Decode(&n.Error)
	}
	return stream.Skip()
}

func (n nodeStatus) refused(method string) error {
	if n.Error == "" && n.Status != "error" {
		return nil
	}
	// The code alone, while it is one word: other text there may be a page quoting the request's keyed path.
	if rippledCode.MatchString(n.Error) {
		return fmt.Errorf("XRPL node rejected the %s request: %q", method, n.Error)
	}
	return fmt.Errorf("XRPL node rejected the %s request with no rippled error code", method)
}

var rippledCode = regexp.MustCompile(`^[A-Za-z][A-Za-z_]{0,39}$`)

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
		NetworkID *uint32 `json:"network_id"`
	} `json:"info"`
}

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
	// The root of the ledger's transaction tree.
	TransactionHash string `json:"transaction_hash"`
}

func (l *ledgerBody) read(stream *httpclient.JSONStream, key string) error {
	switch key {
	case "transaction_hash":
		return stream.Decode(&l.TransactionHash)
	case "ledger_hash":
		return stream.Decode(&l.LedgerHash)
	case "ledger_index":
		return stream.Decode(&l.LedgerIndex)
	case "parent_hash":
		return stream.Decode(&l.ParentHash)
	case "close_time":
		return stream.Decode(&l.CloseTime)
	case "closed":
		return stream.Decode(&l.Closed)
	}
	return stream.Skip()
}

// rippled spells it two ways: a quoted string in the ledger object, a number in the result.
type ledgerIndex uint64

func (l *ledgerIndex) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		// Its reason alone: a NumError quotes the whole text.
		return fmt.Errorf("XRPL ledger index is no unsigned integer: %w", errors.Unwrap(err))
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
	Meta     *transactionMeta `json:"meta"`
	MetaData *transactionMeta `json:"metaData"`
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
	TransactionIndex  uint64        `json:"TransactionIndex"`
	TransactionResult string        `json:"TransactionResult"`
	AffectedNodes     affectedNodes `json:"AffectedNodes"`
}

// Decoded one entry at a time, keeping only what the decoder reads: a node's empty entries cost it nothing kept.
type affectedNodes []AffectedNode

func (nodes *affectedNodes) UnmarshalJSON(data []byte) error {
	// A repeated key would append past the count's cap, where a plain slice would keep only the last list.
	if *nodes != nil {
		return errors.New("AffectedNodes is listed twice")
	}
	*nodes = affectedNodes{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token == nil {
		return err
	}
	if token != json.Delim('[') {
		return fmt.Errorf("AffectedNodes is %v, not an array", token)
	}
	for count := 0; decoder.More(); count++ {
		if count == maxReadAffectedNodes {
			return fmt.Errorf("%w: past %d", errTooManyAffectedNodes, maxReadAffectedNodes)
		}
		var node metaAffectedNode
		if err := decoder.Decode(&node); err != nil {
			return err
		}
		if converted, read := affectedNodeOf(node); read {
			*nodes = append(*nodes, converted)
		}
	}
	_, err = decoder.Token()
	return err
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

func observationOf(header scan.BlockHeader, index int, decoded ledgerTransaction) (Observation, error) {
	body := decoded.transactionBody
	if decoded.TxJSON != nil {
		body = *decoded.TxJSON
	}
	hash := decoded.Hash
	if hash == "" {
		hash = body.Hash
	}
	if strings.TrimSpace(hash) == "" {
		return Observation{}, fmt.Errorf(
			"XRPL ledger %d transaction %d has no hash", header.Position, index)
	}

	meta := decoded.Meta
	if meta == nil {
		meta = decoded.MetaData
	}
	if meta == nil {
		// Without metadata the transaction would decode as a fee-only burn.
		return Observation{}, fmt.Errorf(
			"XRPL transaction %s in ledger %d has no metadata", hash, header.Position)
	}
	if strings.TrimSpace(meta.TransactionResult) == "" {
		return Observation{}, fmt.Errorf("XRPL transaction %s metadata has no result", hash)
	}

	return Observation{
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
		AffectedNodes:     meta.AffectedNodes,
	}, nil
}

// Only the entries the decoder reads: an offer book or a directory a transaction crosses moves no balance.
func affectedNodeOf(node metaAffectedNode) (AffectedNode, bool) {
	var entry *metaNode
	created := false
	switch {
	case node.CreatedNode != nil:
		entry, created = node.CreatedNode, true
	case node.ModifiedNode != nil:
		entry = node.ModifiedNode
	case node.DeletedNode != nil:
		entry = node.DeletedNode
	default:
		return AffectedNode{}, false
	}
	if entry.LedgerEntryType != EntryTypeAccountRoot && entry.LedgerEntryType != EntryTypeRippleState {
		return AffectedNode{}, false
	}
	return balanceNodeOf(entry, created), true
}

func balanceNodeOf(node *metaNode, created bool) AffectedNode {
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
