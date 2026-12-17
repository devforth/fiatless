package solana

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// Wraps the scanner's only skip sentinel; blockAt proves it with a second RPC.
var ErrSlotSkipped = fmt.Errorf(
	"%w: solana slot contains no block", scan.ErrNoBlockAtPosition)

// The scanner's named waits on a node that cannot serve the slot it must read; each retries that slot.
const (
	// The node, or one backend of a pool, lists past blocks it does not hold: pruned, or restarted from a snapshot.
	NodeHistoryUnavailable = "solana_node_history_unavailable"
	NodeResponseTooLarge   = "solana_node_response_too_large"
	// An answer carrying more after its block (an error, which JSON-RPC forbids beside it, or a second result), or a
	// block without exactly one transaction list.
	NodeAnswerMalformed = "solana_node_answer_malformed"
	// A transaction the node rendered in a shape this release cannot read; it does not clear by itself.
	TransactionUnreadable = "solana_transaction_unreadable"
	// No block finished inside the scanner's lease: the node, or the link to it, cannot deliver the next block in time.
	NodeSlowerThanLease = "solana_node_slower_than_lease"
	// A block whose height is not its parent's plus one: heights measure a blockhash's age, so none is taken.
	NodeHeightDiscontinuous = "solana_node_height_discontinuous"
)

// getBlock refuses the whole block if any transaction exceeds this, freezing the chain there.
var maxSupportedTransactionVersion = solanarpc.MaxSupportedTransactionVersion1

// Agave renders a transaction of 96 accounts (v1's lock limit) in about 70 KB; past this one is no transaction.
const maxTransactionBytes = 1 << 20

// 100M CU (SIMD-0286) over the cheapest transaction, votes included (one signature and one write lock:
// 1,020 CU), is under 100,000; past this the answer is no block.
const maxBlockTransactions = 200_000

// Transactions plus effects a step's read keeps of one block: an effect needs a write lock (300 CU) and an account
// carries at most three (lamports, a token owner's two sides), a transaction two more, so 100M CU holds under 1M.
const foregroundBudget = 1 << 20

// The scanner's own read of a block keeps at most this; past it the block is refused as NodeResponseTooLarge.
func (s *RPCSource) ForegroundBudget() (weight int, refusal string) {
	return foregroundBudget, NodeResponseTooLarge
}

type RPC interface {
	// The head: the newest block at the commitment, its slot and its hash, in one call that is not getBlock.
	GetLatestBlockhash(
		ctx context.Context, commitment solanarpc.CommitmentType,
	) (*solanarpc.GetLatestBlockhashResult, error)
	GetBlocks(
		ctx context.Context,
		startSlot uint64,
		endSlot *uint64,
		commitment solanarpc.CommitmentType,
	) (solanarpc.BlocksResult, error)
	// Headers and the skip proof; they carry no transactions.
	GetBlockWithOpts(
		ctx context.Context,
		slot uint64,
		opts *solanarpc.GetBlockOpts,
	) (*solanarpc.GetBlockResult, error)
	// The full block: its answer is read a transaction at a time, never held whole.
	RPCCallWithCallback(
		ctx context.Context,
		method string,
		params []any,
		callback func(*http.Request, *http.Response) error,
	) error
}

var (
	_ RPC                       = (*solanarpc.Client)(nil)
	_ scan.Source[Observation]  = (*RPCSource)(nil)
	_ scan.Decoder[Observation] = (*Decoder)(nil)
)

type RPCSource struct {
	rpc            RPC
	clock          func() time.Time
	commitment     solanarpc.CommitmentType
	passUnreadable map[string]string
	empty          emptySlots
}

// What finalized answers proved of empty slots: a block names its parent, so every slot between is empty,
// and the last getBlocks list names the block whose read, which the scanner makes anyway, proves a slot it skips.
// Each slot of a gap cost four getBlock calls; once its gap is proved it costs none, and a gap the list names none.
type emptySlots struct {
	mu sync.Mutex
	// (parent, block): every slot strictly between is empty. The newest few; the scanner reads in order.
	gaps [64][2]uint64
	next int
	// The last getBlocks answer, ascending, for slots from listedFrom on.
	listedFrom uint64
	listed     []uint64
	// Full reads in flight, each closed once it ends.
	reading map[uint64]chan struct{}
}

func (e *emptySlots) record(block, parent uint64) {
	// An omitted parentSlot decodes as 0 and proves nothing.
	if parent == 0 || parent+1 >= block {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.gaps[e.next%len(e.gaps)] = [2]uint64{parent, block}
	e.next++
}

func (e *emptySlots) proven(slot uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, gap := range e.gaps {
		if gap[0] < slot && slot < gap[1] {
			return true
		}
	}
	return false
}

func (e *emptySlots) list(from uint64, slots []uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listedFrom, e.listed = from, slices.Sorted(slices.Values(slots))
}

// For a slot the last list skips: the next block it lists and that block's read in flight, if any.
func (e *emptySlots) awaited(slot uint64) (next uint64, read <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	index, listed := slices.BinarySearch(e.listed, slot)
	if listed || slot < e.listedFrom || index == len(e.listed) {
		return 0, nil
	}
	return e.listed[index], e.reading[e.listed[index]]
}

// Marks slot's full read in flight until the returned func runs.
func (e *emptySlots) reads(slot uint64) func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, already := e.reading[slot]; already {
		return func() {}
	}
	if e.reading == nil {
		e.reading = map[uint64]chan struct{}{}
	}
	done := make(chan struct{})
	e.reading[slot] = done
	return func() {
		e.mu.Lock()
		delete(e.reading, slot)
		e.mu.Unlock()
		close(done)
	}
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Commitment defaults to finalized; `processed` is not legal for getBlock.
	Commitment solanarpc.CommitmentType
	// Signature to block hash, both base58: unreadable transactions an operator proved touch no tracked address.
	PassUnreadable map[string]string
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Solana RPC is required")
	}
	source := &RPCSource{
		rpc:            rpc,
		clock:          config.Clock,
		commitment:     config.Commitment,
		passUnreadable: config.PassUnreadable,
	}
	if source.clock == nil {
		source.clock = time.Now
	}
	if source.commitment == "" {
		source.commitment = solanarpc.CommitmentFinalized
	}
	if source.commitment == solanarpc.CommitmentProcessed {
		return nil, errors.New("Solana getBlock does not support the processed commitment")
	}
	return source, nil
}

// ParsePassUnreadable reads "<signature>@<block hash>" entries, comma-separated, base58 or 0x-hex.
func ParsePassUnreadable(value string) (map[string]string, error) {
	passed := map[string]string{}
	position := 0
	for entry := range strings.SplitSeq(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		position++
		signature, blockHash, _ := strings.Cut(entry, "@")
		normalizedSignature, signatureErr := NormalizeSignature(signature)
		normalizedBlock, blockErr := normalizeHash("block hash", blockHash, chainhash.Block)
		if signatureErr != nil || blockErr != nil {
			// By position, never quoted: /readyz shows it unauthenticated, and a value pasted by mistake may be a key.
			return nil, fmt.Errorf("entry %d is not <signature>@<block hash> (%v): correct it and recreate the api "+
				"with the new environment", position, cmp.Or(signatureErr, blockErr))
		}
		passed[normalizedSignature] = normalizedBlock
	}
	return passed, nil
}

// A confirmed or finalized bank's latest blockhash is its own block's, so one call names the head's slot and hash; a
// getBlock here would spend a provider's per-method cap, the scanner's whole block budget.
func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	latest, err := s.rpc.GetLatestBlockhash(ctx, s.commitment)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read the Solana head: %w", err)
	}
	if latest == nil || latest.Value == nil || latest.Context.Slot == 0 || allZero(latest.Value.Blockhash[:]) {
		return scan.Heads{}, errors.New("the Solana node answered getLatestBlockhash with no slot or no blockhash")
	}
	head := scan.Head{Position: latest.Context.Slot, Hash: latest.Value.Blockhash.String()}
	heads := scan.Heads{Observed: head, ObservedAt: s.clock().UTC()}
	if s.commitment == solanarpc.CommitmentFinalized {
		finalized := head
		heads.Finalized = &finalized
	}
	return heads, nil
}

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsNone)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(position, block)
}

// A transaction without metadata has unknowable deltas and is refused.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
	visit func(Observation) error,
) (scan.BlockHeader, error) {
	if err := s.knownEmpty(ctx, position); err != nil {
		return scan.BlockHeader{}, err
	}
	done := s.empty.reads(position)
	header, err := s.streamBlock(ctx, position, visit)
	done()
	if read, ok := errors.AsType[settled](err); ok {
		return scan.BlockHeader{}, read.err
	}
	if err == nil {
		return header, nil
	}
	return scan.BlockHeader{}, s.unavailable(ctx, position, err)
}

// An outcome of a block the node did serve: never a reason to ask whether the slot holds one.
type settled struct{ err error }

func (s settled) Error() string { return s.err.Error() }

// Not full: full carries every inner instruction's data, which a sender sizes and solana-go decodes in
// quadratic time. Each transaction is decoded as it arrives, so an answer of any size is read.
func (s *RPCSource) streamBlock(
	ctx context.Context, position uint64, visit func(Observation) error,
) (scan.BlockHeader, error) {
	params := []any{position, map[string]any{
		"encoding": solanago.EncodingJSON, "commitment": s.commitment,
		"transactionDetails": solanarpc.TransactionDetailsAccounts, "rewards": false,
		"maxSupportedTransactionVersion": maxSupportedTransactionVersion,
	}}
	var header scan.BlockHeader
	err := s.rpc.RPCCallWithCallback(solanaclient.Streamed(ctx), "getBlock", params,
		func(_ *http.Request, response *http.Response) error {
			if response.StatusCode != http.StatusOK {
				return answerError(response)
			}
			var err error
			header, err = s.readAnswer(newAnswerStream(response.Body, maxTransactionBytes), position, visit)
			return err
		})
	return header, err
}

// Anything but a 200 is the node's refusal, read before any transaction is, so the client may retry a 429.
func answerError(response *http.Response) error {
	body, err := httpclient.ReadBody(response.Body, 1<<20)
	if err == nil {
		var answer struct {
			Error *jsonrpc.RPCError `json:"error"`
		}
		if json.Unmarshal(body, &answer) == nil && answer.Error != nil {
			return answer.Error
		}
	}
	return jsonrpc.NewHTTPError(response.StatusCode,
		fmt.Errorf("the node answered getBlock with HTTP %d", response.StatusCode))
}

func (s *RPCSource) readAnswer(
	stream *answerStream, position uint64, visit func(Observation) error,
) (scan.BlockHeader, error) {
	var header *scan.BlockHeader
	if err := stream.Open('{'); err != nil {
		return scan.BlockHeader{}, err
	}
	// The client retries a 429, so nothing may follow a result it already handed over.
	afterTheBlock := func(key string) error {
		return settled{&scan.ReadFailure{Reason: NodeAnswerMalformed, Err: fmt.Errorf(
			"read Solana slot %d: the node answered getBlock with %q after the block, which JSON-RPC forbids, so "+
				"the node or a proxy in front of it is broken; point SOLANA_NODE_URL at another node", position, key)}}
	}
	err := stream.Fields(func(key string) error {
		switch key {
		case "error":
			// A proxy may send "error":null on success: null is no error, before or after the block.
			var refusal *jsonrpc.RPCError
			if err := stream.Decode(&refusal); err != nil || refusal == nil {
				return err
			}
			if header != nil {
				return afterTheBlock(key)
			}
			// Before any result: nothing was handed over, so a 429 may be retried.
			return refusal
		case "result":
			if header != nil {
				return afterTheBlock(key)
			}
			token, err := stream.Token()
			if err != nil || token == nil {
				return err
			}
			if token != json.Delim('{') {
				return fmt.Errorf("getBlock answered %v, not a block", token)
			}
			read, err := s.readBlock(stream, position, visit)
			header = &read
			var done settled
			if err != nil && !errors.As(err, &done) {
				// The node served a block here, so its slot is not in question.
				err = settled{fmt.Errorf("read Solana slot %d: %w", position, err)}
			}
			return err
		}
		return stream.Skip()
	})
	switch {
	case err != nil:
		return scan.BlockHeader{}, err
	case header == nil:
		return scan.BlockHeader{}, solanarpc.ErrNotConfirmed
	}
	return *header, nil
}

// The block's fields as Agave orders them: the hash before the transactions, the time after them.
func (s *RPCSource) readBlock(
	stream *answerStream, position uint64, visit func(Observation) error,
) (scan.BlockHeader, error) {
	var block solanarpc.GetBlockResult
	count, lists := 0, 0
	err := stream.Fields(func(key string) error {
		switch key {
		case "blockhash":
			return stream.Decode(&block.Blockhash)
		case "previousBlockhash":
			return stream.Decode(&block.PreviousBlockhash)
		case "parentSlot":
			return stream.Decode(&block.ParentSlot)
		case "blockTime":
			return stream.Decode(&block.BlockTime)
		case "blockHeight":
			return stream.Decode(&block.BlockHeight)
		case "transactions":
			if allZero(block.Blockhash[:]) {
				return settled{fmt.Errorf("Solana slot %d: the node listed the transactions before the block hash, "+
					"which Agave never does; point SOLANA_NODE_URL at an Agave node", position)}
			}
			// One list, [] for a block of none: a null or second one is not the block, and an absence proof reads it.
			if lists++; lists > 1 || stream.peek() == 'n' {
				return notOneList(position)
			}
			at := blockRef{position: position, blockhash: block.Blockhash, hash: block.Blockhash.String()}
			return s.readTransactions(stream, at, &count, visit)
		}
		return stream.Skip()
	})
	if errors.Is(err, httpclient.ErrElementTooLarge) {
		return scan.BlockHeader{}, tooLarge(position, fmt.Errorf("%w, %d transactions in", err, count))
	}
	if err != nil {
		return scan.BlockHeader{}, err
	}
	if lists == 0 {
		return scan.BlockHeader{}, notOneList(position)
	}
	header, err := blockHeaderOf(position, &block)
	if err != nil {
		return scan.BlockHeader{}, settled{err}
	}
	s.recordParent(position, block.ParentSlot)
	return header, nil
}

func notOneList(position uint64) error {
	return settled{&scan.ReadFailure{Reason: NodeAnswerMalformed, Err: fmt.Errorf(
		"read Solana slot %d: the node answered getBlock with no transaction list, a null one or two, where Agave "+
			"sends exactly one ([] for a block of none), so the node or a proxy in front of it is broken; point "+
			"SOLANA_NODE_URL at another node", position)}}
}

func tooLarge(position uint64, err error) error {
	return settled{&scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
		"read Solana slot %d: the answer holds %w, more than any valid block or transaction does, so the node or a "+
			"proxy in front of it is broken; point SOLANA_NODE_URL at another node, and report it if a healthy node "+
			"answers the same", position, err)}}
}

// The rendering as the node sent it, holding only what the decoder reads; plain types, so a mistyped field
// still leaves the signature readable and the transaction is named, not fatal.
type renderedEntry struct {
	Transaction json.RawMessage `json:"transaction"`
	Meta        *renderedMeta   `json:"meta"`
}

type renderedMeta struct {
	Err               any                    `json:"err"`
	Fee               uint64                 `json:"fee"`
	PreBalances       []uint64               `json:"preBalances"`
	PostBalances      []uint64               `json:"postBalances"`
	PreTokenBalances  []renderedTokenBalance `json:"preTokenBalances"`
	PostTokenBalances []renderedTokenBalance `json:"postTokenBalances"`
}

type renderedTokenBalance struct {
	AccountIndex  uint16  `json:"accountIndex"`
	Mint          string  `json:"mint"`
	Owner         *string `json:"owner"`
	UiTokenAmount *struct {
		Amount   string `json:"amount"`
		Decimals uint8  `json:"decimals"`
	} `json:"uiTokenAmount"`
}

type blockRef struct {
	position  uint64
	blockhash solanago.Hash
	// base58, as stored.
	hash string
}

// More decoders read the protocol's largest block no faster: 9.1 s at 4, 11.4 s at 8.
const maxTransactionDecoders = 4

// Read in order, decoded across cores, handed to visit in order: the protocol's largest block is gigabytes of JSON,
// and one core decodes it in about half a lease. The first error in block order ends the read.
func (s *RPCSource) readTransactions(
	stream *answerStream, at blockRef, count *int, visit func(Observation) error,
) error {
	type decoded struct {
		observation Observation
		passed      bool
		err         error
	}
	type job struct {
		raw   json.RawMessage
		index int
		out   chan decoded
	}
	workers := max(1, min(runtime.GOMAXPROCS(0), maxTransactionDecoders))
	jobs := make(chan job, workers)
	inOrder := make(chan chan decoded, 4*workers)
	var decoders sync.WaitGroup
	for range workers {
		decoders.Go(func() {
			for next := range jobs {
				var result decoded
				result.passed, result.err = s.recoverRead(at, next.index,
					func() string { return firstSignature(next.raw) }, func() (passed bool, err error) {
						result.observation, passed, err = s.decodeTransaction(next.raw, at, next.index)
						return passed, err
					})
				next.out <- result
			}
		})
	}
	var failed atomic.Bool
	visited := make(chan error, 1)
	go func() {
		var first error
		for out := range inOrder {
			result := <-out
			switch {
			case first != nil, result.passed:
			case result.err != nil:
				first = result.err
			default:
				_, first = s.recoverRead(at, int(result.observation.TransactionIndex), //nolint:gosec // G115: the counter it came from
					func() string { return result.observation.Signature }, func() (bool, error) {
						if err := visit(result.observation); err != nil {
							return false, settled{err}
						}
						return false, nil
					})
			}
			if first != nil {
				failed.Store(true)
			}
		}
		visited <- first
	}()
	read := stream.Array(func() error {
		if failed.Load() {
			return errVisitEnded
		}
		if *count == maxBlockTransactions {
			return tooLarge(at.position, fmt.Errorf("more than %d transactions", maxBlockTransactions))
		}
		raw, err := stream.Raw()
		if err != nil {
			return err
		}
		out := make(chan decoded, 1)
		inOrder <- out
		jobs <- job{raw: raw, index: *count, out: out}
		*count++
		return nil
	})
	close(jobs)
	close(inOrder)
	decoders.Wait()
	// An error earlier in the block wins over the read's: sequentially it would have ended the read first.
	if first := <-visited; first != nil {
		return first
	}
	return read
}

// Stops the read once visit refused a transaction; that refusal is what the read returns.
var errVisitEnded = errors.New("the block's read stopped at a refused transaction")

// A panic in a goroutine passes every recover but its own and ends the process: here it is the transaction's
// refusal, or passed when the operator's pass names its signature in this block.
func (s *RPCSource) recoverRead(
	at blockRef, index int, signature func() string, read func() (bool, error),
) (passed bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if s.passes(signature(), at) {
				passed, err = true, nil
				return
			}
			err = settled{&scan.ReadFailure{Reason: TransactionUnreadable, Err: fmt.Errorf(
				"Solana slot %d block %s transaction %d: reading it panicked: %v (see "+
					"https://devforth.github.io/fiatless/operate/incidents/halted-scanner#a-solana-transaction-the-scanner-cannot-read)",
				at.position, at.blockhash, index, recovered)}}
		}
	}()
	return read()
}

// The operator proved this transaction, by signature, in this block alone, touches no tracked address.
func (s *RPCSource) passes(signature string, at blockRef) bool {
	key, err := NormalizeSignature(signature)
	passed, ok := s.passUnreadable[key]
	return err == nil && ok && passed == at.hash
}

// The answer's first signature, "" when even that cannot be read.
func firstSignature(raw json.RawMessage) string {
	var entry struct {
		Transaction struct {
			Signatures []string `json:"signatures"`
		} `json:"transaction"`
	}
	if json.Unmarshal(raw, &entry) != nil || len(entry.Transaction.Signatures) == 0 {
		return ""
	}
	return entry.Transaction.Signatures[0]
}

// passed: an unreadable transaction the operator proved harmless, skipped.
func (s *RPCSource) decodeTransaction(raw json.RawMessage, at blockRef, index int) (Observation, bool, error) {
	var entry renderedEntry
	decodeErr := json.Unmarshal(raw, &entry)
	var mistyped *json.UnmarshalTypeError
	if decodeErr != nil && !errors.As(decodeErr, &mistyped) {
		return Observation{}, false, decodeErr
	}
	signature, keys, err := renderedTransaction(entry.Transaction)
	if err == nil && decodeErr != nil {
		err = fmt.Errorf("the transaction's metadata is not the node's rendering: %w", decodeErr)
	}
	if err == nil && entry.Meta != nil {
		err = readableTokenBalances(entry.Meta)
	}
	if err != nil {
		// Passed only while still unreadable, and only in the block the operator's proof named.
		if s.passes(signature, at) {
			return Observation{}, true, nil
		}
		return Observation{}, false, settled{&scan.ReadFailure{Reason: TransactionUnreadable,
			Err: fmt.Errorf("Solana slot %d block %s transaction %d %s: %w (see "+
				"https://devforth.github.io/fiatless/operate/incidents/halted-scanner#a-solana-transaction-the-scanner-cannot-read)",
				at.position, at.blockhash, index,
				signatureOrNone(signature), err)}}
	}
	observation, err := observationOf(at, uint64(index), signature, keys, entry.Meta) //nolint:gosec // G115: a counter from 0
	if err != nil {
		return Observation{}, false, settled{fmt.Errorf("Solana slot %d transaction %d: %w", at.position, index, err)}
	}
	return observation, false, nil
}

// Each mint and owner is a key: a base58 string that decodes to 32 bytes is that key's one spelling.
func readableTokenBalances(meta *renderedMeta) error {
	for _, balances := range [][]renderedTokenBalance{meta.PreTokenBalances, meta.PostTokenBalances} {
		for _, balance := range balances {
			if _, err := solanago.PublicKeyFromBase58(balance.Mint); err != nil {
				return fmt.Errorf("token balance of account %d: mint %.44q: %w", balance.AccountIndex, balance.Mint, err)
			}
			if balance.Owner == nil {
				continue
			}
			if _, err := solanago.PublicKeyFromBase58(*balance.Owner); err != nil {
				return fmt.Errorf("token balance of account %d: owner %.44q: %w", balance.AccountIndex, *balance.Owner, err)
			}
		}
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// transactionDetails accounts: the validator's own parse, every key in the order its balances use, lookups included.
type accountsRendering struct {
	Signatures  []string `json:"signatures"`
	AccountKeys []struct {
		Pubkey string `json:"pubkey"`
	} `json:"accountKeys"`
}

// The first signature ("" when unreadable) and the keys, base58; an error is a transaction this release cannot read.
func renderedTransaction(raw json.RawMessage) (string, []string, error) {
	if isNull(raw) || bytes.TrimSpace(raw)[0] != '{' {
		return "", nil, errors.New("the node served no transaction rendered as json accounts")
	}
	var rendered accountsRendering
	if err := json.Unmarshal(raw, &rendered); err != nil {
		return "", nil, fmt.Errorf("the transaction is not the node's json accounts rendering: %w", err)
	}
	if len(rendered.Signatures) == 0 {
		return "", nil, errors.New("the transaction carries no signature")
	}
	parsedSignature, err := solanago.SignatureFromBase58(rendered.Signatures[0])
	if err != nil {
		return "", nil, fmt.Errorf("first signature %.88q: %w", rendered.Signatures[0], err)
	}
	signature := parsedSignature.String()
	if len(rendered.AccountKeys) == 0 {
		return signature, nil, errors.New("the transaction names no account")
	}
	keys := make([]string, 0, len(rendered.AccountKeys))
	for index, key := range rendered.AccountKeys {
		if _, err := solanago.PublicKeyFromBase58(key.Pubkey); err != nil {
			return signature, nil, fmt.Errorf("account key %d %.44q: %w", index, key.Pubkey, err)
		}
		keys = append(keys, key.Pubkey)
	}
	return signature, keys, nil
}

func signatureOrNone(signature string) string {
	if signature == "" {
		return "(no readable signature)"
	}
	return signature
}

// Must exceed the longest run of consecutive skips (64 at finalized is a cluster halt); not a knob.
const skipConfirmLookahead uint64 = 64

// Providers rewrite getBlock's error codes, so getBlocks names the next block, and that block's parent
// proves the slot empty: a lagging, pruned or snapshot-restarted backend lists past slots it lacks.
func (s *RPCSource) blockAt(
	ctx context.Context,
	position uint64,
	details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	if err := s.knownEmpty(ctx, position); err != nil {
		return nil, err
	}
	block, err := s.getBlock(ctx, position, details)
	if err == nil && block != nil {
		return block, nil
	}
	if err == nil {
		err = solanarpc.ErrNotConfirmed
	}
	return nil, s.unavailable(ctx, position, err)
}

// nil when position must be read: ErrSlotSkipped for a slot a block's parent already proved empty, after waiting for
// the read in flight that will prove one the last list skips; a prefetch does not read such a slot, its step does.
func (s *RPCSource) knownEmpty(ctx context.Context, position uint64) error {
	next, read := s.empty.awaited(position)
	if read != nil {
		select {
		case <-read:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	switch {
	case s.empty.proven(position):
		return fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
	case next > 0 && read == nil && httpclient.IsBackground(ctx):
		return fmt.Errorf("Solana slot %d is not listed: its step reads it once block %d is read", position, next)
	}
	return nil
}

// Only at finalized: a confirmed block's parent and list can still change.
func (s *RPCSource) recordParent(block, parent uint64) {
	if s.commitment == solanarpc.CommitmentFinalized {
		s.empty.record(block, parent)
	}
}

// Why the node served no block at position: the slot was skipped, the node lacks it, or the read failed.
func (s *RPCSource) unavailable(ctx context.Context, position uint64, err error) error {
	if errors.Is(err, solanaclient.ErrResponseTooLarge) {
		return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
			"read Solana slot %d: the answer is far larger than any block the cluster has produced, so the node or "+
				"a proxy in front of it is likely broken; point SOLANA_NODE_URL at another node, and report it if a "+
				"healthy node answers the same: %w", position, err)}
	}
	fetchErr := fmt.Errorf("read Solana slot %d: %w", position, err)
	// A refusal says nothing of the slot, and asking whether it was skipped spends the quota that refused it.
	if solanaclient.Refused(err) {
		return fetchErr
	}

	end := position + skipConfirmLookahead
	slots, listErr := s.rpc.GetBlocks(ctx, position, &end, s.commitment)
	if listErr != nil {
		return errors.Join(fetchErr,
			fmt.Errorf("confirm whether Solana slot %d was skipped: %w", position, listErr))
	}
	if s.commitment == solanarpc.CommitmentFinalized {
		s.empty.list(position, slots)
	}
	// The next block's read in flight, which its step needs anyway, proves the gap without a call of ours.
	if err := s.knownEmpty(ctx, position); err != nil {
		return err
	}
	next := uint64(0)
	for _, slot := range slots {
		if slot == position {
			// The node produced a block here and could not serve it.
			return fetchErr
		}
		if slot > position && (next == 0 || slot < next) {
			next = slot
		}
	}
	if next == 0 {
		return errors.Join(fetchErr, fmt.Errorf(
			"Solana node listed no block in slots [%d,%d], so it cannot confirm slot %d is empty",
			position, end, position))
	}
	later, err := s.getBlock(ctx, next, solanarpc.TransactionDetailsNone)
	if err == nil && later == nil {
		err = solanarpc.ErrNotConfirmed
	}
	if err != nil {
		return errors.Join(fetchErr, fmt.Errorf(
			"read Solana slot %d to confirm slot %d is empty: %w", next, position, err))
	}
	// A missing parentSlot decodes as 0 and proves nothing.
	if later.ParentSlot >= position || later.ParentSlot == 0 {
		return &scan.ReadFailure{Reason: NodeHistoryUnavailable, Err: errors.Join(fetchErr, fmt.Errorf(
			"Solana node lists slot %d as the next block after slot %d, but block %d names slot %d as its "+
				"parent: the node does not hold every block from slot %d on (it was pruned, or restarted from a "+
				"snapshot), so the scanner waits on slot %d; if this lasts, point SOLANA_NODE_URL at a node that "+
				"keeps them (https://devforth.github.io/fiatless/operate/alerts/scanners#scannerbehindhead)",
			next, position, next, later.ParentSlot, position, position))}
	}
	return fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
}

func (s *RPCSource) getBlock(
	ctx context.Context, slot uint64, details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	// json: the validator's own parse; a wire encoding needs a decoder of ours to agree with Agave's forever.
	block, err := s.rpc.GetBlockWithOpts(ctx, slot, &solanarpc.GetBlockOpts{
		Encoding:                       solanago.EncodingJSON,
		Commitment:                     s.commitment,
		TransactionDetails:             details,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
	if err == nil && block != nil {
		s.recordParent(slot, block.ParentSlot)
	}
	return block, err
}

func blockHeaderOf(position uint64, block *solanarpc.GetBlockResult) (scan.BlockHeader, error) {
	if block.BlockTime == nil {
		return scan.BlockHeader{}, fmt.Errorf(
			"Solana slot %d reports no block time", position)
	}
	if allZero(block.Blockhash[:]) {
		return scan.BlockHeader{}, fmt.Errorf("Solana slot %d reports a zero blockhash", position)
	}
	if allZero(block.PreviousBlockhash[:]) {
		// The node substitutes the all-zero hash when the parent has been pruned.
		return scan.BlockHeader{}, fmt.Errorf(
			"Solana slot %d has no parent hash; its parent was removed by ledger cleanup",
			position)
	}
	header := scan.BlockHeader{
		Position:   position,
		Hash:       block.Blockhash.String(),
		ParentHash: block.PreviousBlockhash.String(),
		BlockTime:  time.Unix(int64(*block.BlockTime), 0).UTC(),
	}
	if block.BlockHeight != nil {
		// Heights, unlike slots, never skip; lastValidBlockHeight and the sweep no-send proof use them.
		header.Metadata = map[string]any{"block_height": *block.BlockHeight}
	}
	return header, nil
}

// Each produced block is its parent's height plus one, so stored heights count the blocks the scanner linked: a
// blockhash's age is never a node's number. A parent with no height starts the count.
func HeightFollowsParent(parent json.RawMessage, child scan.BlockHeader) error {
	var stored struct {
		Height *uint64 `json:"block_height"`
	}
	if len(parent) > 0 {
		if err := json.Unmarshal(parent, &stored); err != nil {
			return fmt.Errorf("read the stored height of Solana slot %d's parent: %w", child.Position, err)
		}
	}
	if stored.Height == nil {
		return nil
	}
	height, ok := child.Metadata["block_height"].(uint64)
	if ok && height == *stored.Height+1 {
		return nil
	}
	given := "none"
	if ok {
		given = fmt.Sprint(height)
	}
	return &scan.ReadFailure{Reason: NodeHeightDiscontinuous, Err: fmt.Errorf(
		"read Solana slot %d: the node gives block %s height %s, but its parent %s is at height %d and each "+
			"produced block adds exactly one, so the node or a proxy in front of it is broken; the scanner reads the "+
			"slot again every cycle; point SOLANA_NODE_URL at another node "+
			"(https://devforth.github.io/fiatless/operate/alerts/scanners#scannerbehindhead)", child.Position, child.Hash, given, child.ParentHash,
		*stored.Height)}
}

func observationOf(
	at blockRef,
	index uint64,
	signature string,
	keys []string,
	meta *renderedMeta,
) (Observation, error) {
	if meta == nil {
		return Observation{}, errors.New(
			"transaction has no metadata; its fee and balance changes are unknowable")
	}
	return Observation{
		// The first signature is the transaction's id on Solana.
		Signature:         signature,
		BlockHash:         at.hash,
		Slot:              at.position,
		TransactionIndex:  index,
		AccountKeys:       keys,
		PreBalances:       meta.PreBalances,
		PostBalances:      meta.PostBalances,
		FeeLamports:       meta.Fee,
		Succeeded:         meta.Err == nil,
		PreTokenBalances:  tokenBalancesOf(meta.PreTokenBalances),
		PostTokenBalances: tokenBalancesOf(meta.PostTokenBalances),
	}, nil
}

// A missing uiTokenAmount becomes "", not zero: refused for allowlisted mints, ignored otherwise.
func tokenBalancesOf(balances []renderedTokenBalance) []TokenBalance {
	if len(balances) == 0 {
		return nil
	}
	converted := make([]TokenBalance, 0, len(balances))
	for _, balance := range balances {
		entry := TokenBalance{AccountIndex: balance.AccountIndex, Mint: balance.Mint, Owner: balance.Owner}
		if balance.UiTokenAmount != nil {
			entry.RawAmount = balance.UiTokenAmount.Amount
			entry.Decimals = balance.UiTokenAmount.Decimals
		}
		converted = append(converted, entry)
	}
	return converted
}
