package solana

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"
	solanaclient "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/httpclient"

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
	// An answer carrying more after its block: an error (JSON-RPC forbids both) or a second result.
	NodeAnswerMalformed = "solana_node_answer_malformed"
	// A transaction the node rendered in a shape this release cannot read; it does not clear by itself.
	TransactionUnreadable = "solana_transaction_unreadable"
)

// getBlock refuses the whole block if any transaction exceeds this, freezing the chain there.
var maxSupportedTransactionVersion = solanarpc.MaxSupportedTransactionVersion1

// A stalled cluster errors instead of an unbounded getBlocks range.
const defaultHeadLookback uint64 = 256

// Agave renders a transaction of 96 accounts (v1's lock limit) in about 70 KB; past this one is no transaction.
const maxTransactionBytes = 1 << 20

// 100M CU (SIMD-0286) over the cheapest transaction, votes included (one signature and one write lock:
// 1,020 CU), is under 100,000; past this the answer is no block.
const maxBlockTransactions = 200_000

type RPC interface {
	GetSlot(ctx context.Context, commitment solanarpc.CommitmentType) (uint64, error)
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
	headLookback   uint64
	passUnreadable map[string]string
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Commitment defaults to finalized; `processed` is not legal for getBlock.
	Commitment   solanarpc.CommitmentType
	HeadLookback uint64
	// Signature to block hash, both 0x-hex: unreadable transactions an operator proved touch no tracked address.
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
		headLookback:   config.HeadLookback,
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
	if source.headLookback == 0 {
		source.headLookback = defaultHeadLookback
	}
	return source, nil
}

// ParsePassUnreadable reads "<signature>@<block hash>" entries, comma-separated, base58 or 0x-hex.
func ParsePassUnreadable(value string) (map[string]string, error) {
	passed := map[string]string{}
	position := 0
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		position++
		signature, blockHash, _ := strings.Cut(entry, "@")
		normalizedSignature, signatureErr := NormalizeSignature(signature)
		normalizedBlock, blockErr := normalizeHash("block hash", blockHash, blockhashBytes)
		if signatureErr != nil || blockErr != nil {
			// By position, never quoted: /readyz shows it unauthenticated, and a value pasted by mistake may be a key.
			return nil, fmt.Errorf("entry %d is not <signature>@<block hash> (%v): correct it and recreate the api "+
				"with the new environment", position, cmp.Or(signatureErr, blockErr))
		}
		passed[normalizedSignature] = normalizedBlock
	}
	return passed, nil
}

// getSlot's slot is often empty and a head needs a hash, so walk back to the newest block.
func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	tip, err := s.rpc.GetSlot(ctx, s.commitment)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read Solana slot: %w", err)
	}
	slot, err := s.newestSlotWithBlock(ctx, tip)
	if err != nil {
		return scan.Heads{}, err
	}
	header, err := s.Header(ctx, slot)
	if err != nil {
		return scan.Heads{}, err
	}

	head := scan.Head{Position: header.Position, Hash: header.Hash}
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
	header, err := s.streamBlock(ctx, position, visit)
	var read settled
	if errors.As(err, &read) {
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
			header, err = s.readAnswer(httpclient.NewJSONStream(response.Body, maxTransactionBytes), position, visit)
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
	stream *httpclient.JSONStream, position uint64, visit func(Observation) error,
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
	stream *httpclient.JSONStream, position uint64, visit func(Observation) error,
) (scan.BlockHeader, error) {
	var block solanarpc.GetBlockResult
	count := 0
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
			at := blockRef{position: position, blockhash: block.Blockhash,
				hash: "0x" + hex.EncodeToString(block.Blockhash[:])}
			return stream.Array(func() error {
				if count == maxBlockTransactions {
					return tooLarge(position, fmt.Errorf("more than %d transactions", maxBlockTransactions))
				}
				count++
				return s.readTransaction(stream, at, count-1, visit)
			})
		}
		return stream.Skip()
	})
	if errors.Is(err, httpclient.ErrElementTooLarge) {
		return scan.BlockHeader{}, tooLarge(position, fmt.Errorf("%w, %d transactions in", err, count))
	}
	if err != nil {
		return scan.BlockHeader{}, err
	}
	header, err := blockHeaderOf(position, &block)
	if err != nil {
		return scan.BlockHeader{}, settled{err}
	}
	return header, nil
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
	// 0x-hex, as stored.
	hash string
}

func (s *RPCSource) readTransaction(
	stream *httpclient.JSONStream, at blockRef, index int, visit func(Observation) error,
) error {
	var entry renderedEntry
	decodeErr := stream.Decode(&entry)
	var mistyped *json.UnmarshalTypeError
	if decodeErr != nil && !errors.As(decodeErr, &mistyped) {
		return decodeErr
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
		passKey, _ := NormalizeSignature(signature)
		if passed, ok := s.passUnreadable[passKey]; ok && passed == at.hash {
			return nil
		}
		return settled{&scan.ReadFailure{Reason: TransactionUnreadable,
			Err: fmt.Errorf("Solana slot %d block %s transaction %d %s: %w (docs/runbooks/halted-chain-recovery.md, "+
				"A Solana transaction the scanner cannot read)", at.position, at.blockhash, index,
				signatureOrNone(signature), err)}}
	}
	observation, err := observationOf(at, uint64(index), signature, keys, entry.Meta)
	if err != nil {
		return settled{fmt.Errorf("Solana slot %d transaction %d: %w", at.position, index, err)}
	}
	if err := visit(observation); err != nil {
		return settled{err}
	}
	return nil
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

func (s *RPCSource) newestSlotWithBlock(ctx context.Context, tip uint64) (uint64, error) {
	start := uint64(0)
	if tip > s.headLookback {
		start = tip - s.headLookback
	}
	slots, err := s.rpc.GetBlocks(ctx, start, &tip, s.commitment)
	if err != nil {
		return 0, fmt.Errorf("list Solana blocks in slots [%d,%d]: %w", start, tip, err)
	}
	newest := uint64(0)
	found := false
	for _, slot := range slots {
		// The maximum rather than the last element: a node that violates the
		// documented ascending order must not walk the head backwards.
		if slot > tip {
			return 0, fmt.Errorf(
				"Solana node listed slot %d beyond the requested tip %d", slot, tip)
		}
		if !found || slot > newest {
			newest, found = slot, true
		}
	}
	if !found {
		return 0, fmt.Errorf(
			"Solana produced no block in slots [%d,%d]; the cluster is not advancing", start, tip)
	}
	return newest, nil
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
	block, err := s.getBlock(ctx, position, details)
	if err == nil && block != nil {
		return block, nil
	}
	if err == nil {
		err = solanarpc.ErrNotConfirmed
	}
	return nil, s.unavailable(ctx, position, err)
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
				"keeps them (docs/runbooks/lane-backlog-alerts.md, ScannerBehindHead)",
			next, position, next, later.ParentSlot, position, position))}
	}
	return fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
}

func (s *RPCSource) getBlock(
	ctx context.Context, slot uint64, details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	// json: the validator's own parse; a wire encoding needs a decoder of ours to agree with Agave's forever.
	return s.rpc.GetBlockWithOpts(ctx, slot, &solanarpc.GetBlockOpts{
		Encoding:                       solanago.EncodingJSON,
		Commitment:                     s.commitment,
		TransactionDetails:             details,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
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
		Hash:       "0x" + hex.EncodeToString(block.Blockhash[:]),
		ParentHash: "0x" + hex.EncodeToString(block.PreviousBlockhash[:]),
		BlockTime:  time.Unix(int64(*block.BlockTime), 0).UTC(),
	}
	if block.BlockHeight != nil {
		// Heights, unlike slots, never skip; lastValidBlockHeight and the sweep no-send proof use them.
		header.Metadata = map[string]any{"block_height": *block.BlockHeight}
	}
	return header, nil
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
