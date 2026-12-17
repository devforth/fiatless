package ops

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

const (
	tronAddressVersion byte = 0x41
	// tronruntime.MainnetReference: importing it cycles through confirmationworker's tests.
	tronMainnetReference = "0x2b6653dc"
	// A node's answer past this is refused unread.
	tronAnswerLimit = 256 << 20
	// -node's setting, as ArchiveURLSetting is -archive's.
	TronTraceURLSetting = "FIATLESS_TRON_TRACE_NODE_URL"
)

var (
	ErrTronPassMovesTracked = errors.New("the transaction names an address this deployment tracks")
	ErrTronPassUnproven     = errors.New("the node did not give every answer the proof needs")
)

// The operator's own node is often private; httpclient.Do refuses a redirect into another host.
var tronNodeClient = &http.Client{Transport: httpclient.NewRestrictedTransport(true)}

type TronUnreadableCheckRequest struct {
	TxID, BlockHash, NodeURL string
	// Opens the network's configured node (TRON_NODE_ADDRESS): -node is the operator's choice, so a pass needs the
	// deployment's own node to record the transaction alike.
	Configured func(ctx context.Context, blockchainID uuid.UUID) (TronTransactionRecorder, func(), error)
}

// The type of a transaction's first contract and the block that executed it, as a node records them.
type TronTransactionRecorder interface {
	TronTransaction(ctx context.Context, txID string) (contract string, blockNumber int64, err error)
}

// An address the node's answers name, as its chain spells it (Tron in Base58Check), and where it was first read.
type AddressSeen struct {
	Address, Where string
	Tracked        bool
}

type TronUnreadableCheckResult struct {
	BlockchainID        uuid.UUID
	Reference, NodeHost string
	TxID, BlockHash     string
	Contract            string
	BlockNumber         int64
	Tracked, Operations int
	Seen                []AddressSeen
}

// Whether a transaction the Tron scanner cannot read names an address this deployment tracks, read from java-tron's
// own answers and never through this release's decoder. Read-only: it writes nothing.
func CheckTronUnreadable(
	ctx context.Context, db *gorm.DB, request TronUnreadableCheckRequest,
) (TronUnreadableCheckResult, error) {
	var result TronUnreadableCheckResult
	txID, err := chainhash.Transaction(chainhash.Tron, strings.TrimSpace(request.TxID))
	if err != nil {
		return result, fmt.Errorf("-tx must be the transaction id the scanner names: %w", err)
	}
	blockHash, err := chainhash.Block(chainhash.Tron, strings.TrimSpace(request.BlockHash))
	if err != nil {
		return result, fmt.Errorf("-block must be the block hash the scanner names: %w", err)
	}
	node, err := url.Parse(strings.TrimSpace(request.NodeURL))
	if err != nil || node.Hostname() == "" || (node.Scheme != "https" && node.Scheme != "http") {
		return result, errors.New("-node, or " + TronTraceURLSetting + " or its _FILE when -node is left out, must be " +
			"the http(s) URL of a java-tron node's HTTP API on this network")
	}
	if db == nil {
		return result, errors.New("the check requires a database")
	}
	result.TxID, result.BlockHash, result.NodeHost = txID, blockHash, node.Hostname()
	ask := func(method string, body map[string]any) (map[string]any, error) {
		return askTronNode(ctx, node, method, body)
	}

	var networks []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Reference    string    `gorm:"column:reference"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT blockchain_id, reference FROM chain_runtime_identities WHERE namespace = 'tron' ORDER BY reference
	`).Scan(&networks).Error; err != nil {
		return result, fmt.Errorf("load this database's Tron networks: %w", err)
	}
	references := make([]string, 0, len(networks))
	for _, network := range networks {
		references = append(references, network.Reference)
		// As every mainnet node: plain http only where no hop can rewrite the answers the proof rests on, and with no
		// query, where a provider puts its key.
		if network.Reference == tronMainnetReference && node.Scheme == "http" &&
			(publicHost(node.Hostname()) || node.RawQuery != "") {
			return result, errors.New("-node on mainnet must be an https:// URL, or plain http with no query to a " +
				"loopback or private address: over a public network any hop could rewrite the answers this proof rests " +
				"on, and a key in a query crosses any network in the clear")
		}
	}

	genesis, err := ask("getblockbynum", map[string]any{"num": 0})
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrTronPassUnproven, err)
	}
	id, _ := genesis["blockID"].(string)
	if len(id) != 64 {
		return result, fmt.Errorf("%w: getblockbynum 0 gave no genesis block id: check that -node is a java-tron "+
			"HTTP API", ErrTronPassUnproven)
	}
	result.Reference = "0x" + strings.ToLower(id[56:])
	for _, network := range networks {
		if network.Reference == result.Reference {
			result.BlockchainID = network.BlockchainID
		}
	}
	if result.BlockchainID == uuid.Nil {
		return result, fmt.Errorf("%w: the node at %s serves the Tron network whose genesis block id ends %q, and "+
			"this database runs Tron only on %v: point -node at a node of this deployment's network",
			ErrTronPassUnproven, result.NodeHost, result.Reference, references)
	}
	tracked, err := trackedTronAddresses(db.WithContext(ctx), result.BlockchainID)
	if err != nil {
		return result, err
	}
	result.Tracked = len(tracked)

	transaction, err := ask("gettransactionbyid", map[string]any{"value": txID, "visible": true})
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrTronPassUnproven, err)
	}
	contracts, _ := jsonField(transaction, "raw_data", "contract").([]any)
	if id, _ := transaction["txID"].(string); !strings.EqualFold(id, txID) || len(contracts) == 0 {
		return result, fmt.Errorf("%w: gettransactionbyid gave no transaction %s with its contract: check -tx, and "+
			"that -node serves this network", ErrTronPassUnproven, txID)
	}
	result.Contract, _ = jsonField(contracts[0], "type").(string)
	info, err := ask("gettransactioninfobyid", map[string]any{"value": txID, "visible": true})
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrTronPassUnproven, err)
	}
	number, numberErr := jsonInt(info["blockNumber"])
	if id, _ := info["id"].(string); !strings.EqualFold(id, txID) || numberErr != nil {
		return result, fmt.Errorf("%w: gettransactioninfobyid gave no record of transaction %s executing in a "+
			"block: check that -node has processed the block the scanner names", ErrTronPassUnproven, txID)
	}
	result.BlockNumber = number

	// Every TRX the transaction moved, internal transfers included; a node saves those in its info only if configured to.
	balance, err := ask("getblockbalance", map[string]any{"hash": blockHash, "number": number, "visible": true})
	if err != nil {
		return result, fmt.Errorf("%w: %v; the block's balance trace is the record of every TRX the transaction "+
			"moved: point -node at a java-tron node of your own whose storage.balance.history.lookup was true when it "+
			"processed block %d (mainnet TronGrid keeps no balance trace)", ErrTronPassUnproven, err, number)
	}
	traceHash, _ := jsonField(balance, "block_identifier", "hash").(string)
	traceNumber, _ := jsonInt(jsonField(balance, "block_identifier", "number"))
	if !strings.EqualFold(traceHash, blockHash) || traceNumber != number {
		return result, fmt.Errorf("%w: getblockbalance answered block %d %s for block %d %s: the node does not hold "+
			"the transaction in the block the scanner names", ErrTronPassUnproven, traceNumber, traceHash, number,
			blockHash)
	}
	walk := addressWalk{tracked: tracked, first: map[string]string{}, hits: map[string]string{}, spell: tronSpelling}
	walk.walk("gettransactionbyid", transaction, walk.tronText)
	walk.walk("gettransactioninfobyid", info, walk.tronText)
	traces, _ := balance["transaction_balance_trace"].([]any)
	found := false
	for index, entry := range traces {
		if id, _ := jsonField(entry, "transaction_identifier").(string); strings.EqualFold(id, txID) {
			operations, _ := jsonField(entry, "operation").([]any)
			result.Operations += len(operations)
			walk.walk(fmt.Sprintf("getblockbalance.transaction_balance_trace[%d]", index), entry, walk.tronText)
			found = true
		}
	}
	result.Seen = walk.list()
	if !found {
		return result, fmt.Errorf("%w: the balance trace of block %d has no entry for transaction %s",
			ErrTronPassUnproven, number, txID)
	}
	if len(walk.hits) > 0 {
		var named []string
		for _, seen := range result.Seen {
			if seen.Tracked {
				named = append(named, fmt.Sprintf("%s in %s", seen.Address, seen.Where))
			}
		}
		return result, fmt.Errorf("%w: %s; it moves this deployment's money, so it must be read, not skipped: do not "+
			"pass it; report it and wait for a release that reads it", ErrTronPassMovesTracked, strings.Join(named, "; "))
	}
	return result, configuredAgrees(ctx, request.Configured, result)
}

// Answers of -node alone cleared a skip; the network's configured node must record the transaction alike.
func configuredAgrees(
	ctx context.Context, open func(context.Context, uuid.UUID) (TronTransactionRecorder, func(), error),
	result TronUnreadableCheckResult,
) error {
	if open == nil {
		return fmt.Errorf("%w: the network's configured node (TRON_NODE_ADDRESS) was not read to confirm "+
			"-node's answers: run the check in the api's environment", ErrTronPassUnproven)
	}
	node, release, err := open(ctx, result.BlockchainID)
	if err != nil {
		return fmt.Errorf("%w: the network's configured node (TRON_NODE_ADDRESS) could not be read to confirm "+
			"-node's answers: %s", ErrTronPassUnproven, nodeAnswer(err))
	}
	defer release()
	contract, number, err := node.TronTransaction(ctx, result.TxID)
	if err != nil {
		return fmt.Errorf("%w: the configured node (TRON_NODE_ADDRESS) gave no record of transaction %s that "+
			"-node reads in block %d: %s", ErrTronPassUnproven, result.TxID, result.BlockNumber, nodeAnswer(err))
	}
	if contract != result.Contract || number != result.BlockNumber {
		return fmt.Errorf("%w: the configured node (TRON_NODE_ADDRESS) records transaction %s as %s in block %d, "+
			"and -node as %s in block %d: one of them answers for another chain or another transaction, so the "+
			"proof stands on neither", ErrTronPassUnproven, result.TxID, contract, number, result.Contract,
			result.BlockNumber)
	}
	return nil
}

// As the scanner tracks them, keyed by the 20 bytes behind the 0x41 prefix in hex.
func trackedTronAddresses(db *gorm.DB, blockchainID uuid.UUID) (map[string]bool, error) {
	stored, err := scan.TrackedAddresses(db, blockchainID)
	if err != nil {
		return nil, err
	}
	tracked := make(map[string]bool, len(stored))
	for _, address := range stored {
		payload, version, err := base58.CheckDecode(strings.TrimSpace(address))
		if err != nil || version != tronAddressVersion || len(payload) != 20 {
			return nil, fmt.Errorf("tracked address %q is not a Tron Base58Check address, so nothing can be compared "+
				"with it: report the wallets, wallet_meta or chain_signer_bindings row that holds it", address)
		}
		tracked[hex.EncodeToString(payload)] = true
	}
	return tracked, nil
}

type tronHTTPStatus int

func (status tronHTTPStatus) Error() string       { return fmt.Sprintf("HTTP %d", int(status)) }
func (status tronHTTPStatus) HTTPStatusCode() int { return int(status) }

// One call to java-tron's HTTP API. A failed exchange is retried; the node's own refusal ({"Error": ...}) is not.
func askTronNode(ctx context.Context, node *url.URL, method string, body map[string]any) (map[string]any, error) {
	request, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	endpoint := node.JoinPath("wallet", method).String() //nolint:gosec // G125: every caller names a java-tron method literal
	answer, err := retried(ctx, func(ctx context.Context) (map[string]any, error) {
		call, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(request))
		if err != nil {
			return nil, err
		}
		call.Header.Set("Content-Type", "application/json")
		response, err := httpclient.Do(tronNodeClient, call)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		raw, err := httpclient.ReadBody(response.Body, tronAnswerLimit)
		if err != nil {
			return nil, err
		}
		if response.StatusCode/100 != 2 {
			return nil, tronHTTPStatus(response.StatusCode)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var answer map[string]any
		if err := decoder.Decode(&answer); err != nil {
			return nil, fmt.Errorf("an answer that is not a JSON object: %w", err)
		}
		return answer, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %s", method, nodeAnswer(err))
	}
	if refusal, refused := answer["Error"]; refused {
		return nil, fmt.Errorf("%s: the node answered %q", method, truncate(fmt.Sprint(refusal), 300))
	}
	return answer, nil
}

func jsonField(value any, path ...string) any {
	for _, key := range path {
		object, _ := value.(map[string]any)
		value = object[key]
	}
	return value
}

func jsonInt(value any) (int64, error) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, errors.New("not a number")
	}
	return number.Int64()
}

type addressWalk struct {
	// Keyed as the chain's text reader keys them (Tron: the 20 bytes behind 0x41, in hex), which spell turns into the
	// address; first and hits hold where each was read first.
	tracked     map[string]bool
	first, hits map[string]string
	spell       func(key string) string
}

func (w *addressWalk) walk(path string, value any, text func(path, value string)) {
	switch value := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			w.walk(path+"."+key, value[key], text)
		}
	case []any:
		for index, item := range value {
			w.walk(fmt.Sprintf("%s[%d]", path, index), item, text)
		}
	case string:
		text(path, value)
	}
}

func tronSpelling(key string) string {
	payload, _ := hex.DecodeString(key)
	return base58.CheckEncode(payload, tronAddressVersion)
}

// A Base58Check value whole; hex at any offset, so a topic's or ABI word's last 20 bytes, a 41-prefixed value or an
// address packed anywhere into data is found.
func (w *addressWalk) tronText(path, value string) {
	// A Tron address is 34 Base58 characters; decoding long text is quadratic.
	if len(value) <= 40 {
		if payload, version, err := base58.CheckDecode(value); err == nil && version == tronAddressVersion &&
			len(payload) == 20 {
			w.note(path, hex.EncodeToString(payload))
			return
		}
	}
	text := strings.ToLower(value)
	for start := 0; start+40 <= len(text); start++ {
		if w.tracked[text[start:start+40]] {
			w.hit(path, text[start:start+40])
		}
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(text, "0x"))
	switch {
	case err != nil:
	case len(raw) == 21 && raw[0] == tronAddressVersion:
		w.note(path, hex.EncodeToString(raw[1:]))
	case len(raw) == 20:
		w.note(path, hex.EncodeToString(raw))
	case len(raw)%32 == 0 || len(raw)%32 == 4:
		// Topics and log data are 32-byte words; call data has its 4-byte selector before them.
		for word := len(raw) % 32; word+32 <= len(raw); word += 32 {
			// A left-padded address, not an amount: an amount leaves the next 4 bytes zero too.
			if allZero(raw[word:word+12]) && !allZero(raw[word+12:word+16]) {
				w.note(fmt.Sprintf("%s word %d", path, word/32), hex.EncodeToString(raw[word+12:word+32]))
			}
		}
	}
}

func (w *addressWalk) note(path, address string) {
	if _, ok := w.first[address]; !ok {
		w.first[address] = path
	}
	if w.tracked[address] {
		w.hit(path, address)
	}
}

func (w *addressWalk) hit(path, address string) {
	if _, ok := w.hits[address]; !ok {
		w.hits[address] = path
	}
}

func (w *addressWalk) list() []AddressSeen {
	seen := make([]AddressSeen, 0, len(w.first)+len(w.hits))
	add := func(address, where string) {
		seen = append(seen, AddressSeen{Address: w.spell(address), Where: where, Tracked: w.tracked[address]})
	}
	for address, where := range w.first {
		add(address, where)
	}
	for address, where := range w.hits {
		if _, listed := w.first[address]; !listed {
			add(address, where)
		}
	}
	sort.Slice(seen, func(i, j int) bool { return seen[i].Address < seen[j].Address })
	return seen
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

// A name is public: only a literal loopback, private or link-local address is not.
func publicHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return false
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}
	address = address.Unmap()
	return !address.IsLoopback() && !address.IsPrivate() && !address.IsLinkLocalUnicast() && !address.IsUnspecified()
}

func runTronUnreadableCheck(
	ctx context.Context, db *gorm.DB, readers TokenReaders, output io.Writer, args []string,
) error {
	set := flag.NewFlagSet("tron-unreadable-check", flag.ContinueOnError)
	set.SetOutput(output)
	txID := set.String("tx", "", "the transaction the scanner names")
	block := set.String("block", "", "the block the scanner names")
	node := set.String("node", "", "a java-tron HTTP API of this network that keeps balance traces")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	checked, err := CheckTronUnreadable(ctx, db, TronUnreadableCheckRequest{
		TxID: *txID, BlockHash: *block, NodeURL: flagOrSetting(*node, TronTraceURLSetting),
		Configured: configuredTronNode(readers),
	})
	printSeen(output, checked.Seen)
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `transaction %s (%s) in block %d %s names no address this deployment tracks
  node:       %s, the Tron network whose genesis block id ends %s
  network:    %s, %d tracked address(es)
  answers:    gettransactionbyid, gettransactioninfobyid, getblockbalance (%d balance operation(s))

Record this output and the node's three answers in the incident. Then add
  %s@%s
to TRON_CANONICAL_PASS_UNREADABLE (comma-separate several) and recreate the api:
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
A restart keeps the old environment file, so the scanner would not see the entry.
`, checked.TxID, checked.Contract, checked.BlockNumber, checked.BlockHash, checked.NodeHost, checked.Reference,
		checked.BlockchainID, checked.Tracked, checked.Operations, checked.TxID, checked.BlockHash)
	return nil
}

func printSeen(output io.Writer, seen []AddressSeen) {
	if len(seen) == 0 {
		return
	}
	fmt.Fprintf(output, "addresses in the node's answers (%d):\n", len(seen))
	for _, address := range seen {
		mark := ""
		if address.Tracked {
			mark = "  TRACKED"
		}
		fmt.Fprintf(output, "  %s  %s%s\n", address.Address, address.Where, mark)
	}
}

// The configured node, through the reader the CLI opens for a network's tokens.
func configuredTronNode(readers TokenReaders) func(context.Context, uuid.UUID) (TronTransactionRecorder, func(), error) {
	if readers == nil {
		return nil
	}
	return func(ctx context.Context, blockchainID uuid.UUID) (TronTransactionRecorder, func(), error) {
		reader, release, err := readers(ctx, blockchainID)
		if err != nil {
			return nil, nil, err
		}
		node, ok := reader.(TronTransactionRecorder)
		if !ok {
			release()
			return nil, nil, errors.New("the reader of this network's node looks up no transaction")
		}
		return node, release, nil
	}
}
