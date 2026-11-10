package solana

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"
	solanaclient "fiatless/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// Wraps the scanner's only skip sentinel; blockAt proves it with a second RPC.
var ErrSlotSkipped = fmt.Errorf(
	"%w: solana slot contains no block", scan.ErrNoBlockAtPosition)

// The scanner's named waits on a node that cannot serve the slot it must read; each retries that slot.
const (
	// The node, or one backend of a pool, lists past blocks it does not hold: pruned, or restarted from a snapshot.
	NodeHistoryUnavailable = "solana_node_history_unavailable"
	NodeResponseTooLarge   = "solana_node_response_too_large"
	// A transaction the node rendered in a shape this release cannot read; it does not clear by itself.
	TransactionUnreadable = "solana_transaction_unreadable"
)

// getBlock refuses the whole block if any transaction exceeds this, freezing the chain there.
var maxSupportedTransactionVersion = solanarpc.MaxSupportedTransactionVersion1

// A stalled cluster errors instead of an unbounded getBlocks range.
const defaultHeadLookback uint64 = 256

type RPC interface {
	GetSlot(ctx context.Context, commitment solanarpc.CommitmentType) (uint64, error)
	GetBlocks(
		ctx context.Context,
		startSlot uint64,
		endSlot *uint64,
		commitment solanarpc.CommitmentType,
	) (solanarpc.BlocksResult, error)
	GetBlockWithOpts(
		ctx context.Context,
		slot uint64,
		opts *solanarpc.GetBlockOpts,
	) (*solanarpc.GetBlockResult, error)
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
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		signature, blockHash, _ := strings.Cut(entry, "@")
		normalizedSignature, signatureErr := NormalizeSignature(signature)
		normalizedBlock, blockErr := normalizeHash("block hash", blockHash, blockhashBytes)
		if signatureErr != nil || blockErr != nil {
			return nil, fmt.Errorf("%q is not <signature>@<block hash>", entry)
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
) (scan.BlockEnvelope[Observation], error) {
	// Not full: full carries every inner instruction's data, which a sender sizes and solana-go decodes in quadratic time.
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsAccounts)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	header, err := blockHeaderOf(position, block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}

	envelope := scan.BlockEnvelope[Observation]{
		Position: header.Position, Hash: header.Hash,
		ParentHash: header.ParentHash, BlockTime: header.BlockTime, Metadata: header.Metadata,
		Observations: make([]Observation, 0, len(block.Transactions)),
	}
	for index, transaction := range block.Transactions {
		if index > math.MaxInt32 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d has an unreasonable transaction count", position)
		}
		signature, keys, err := renderedTransaction(transaction)
		if err != nil {
			// Passed only while still unreadable, and only in the block the operator's proof named.
			passKey, _ := NormalizeSignature(signature)
			if passed, ok := s.passUnreadable[passKey]; ok && passed == header.Hash {
				continue
			}
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: TransactionUnreadable,
				Err: fmt.Errorf("Solana slot %d block %s transaction %d %s: %w (docs/runbooks/halted-chain-recovery.md, "+
					"A Solana transaction the scanner cannot read)", position, block.Blockhash, index,
					signatureOrNone(signature), err)}
		}
		observation, err := observationOf(header, uint64(index), signature, keys, transaction.Meta)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d transaction %d: %w", position, index, err)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

// transactionDetails accounts: the validator's own parse, every key in the order its balances use, lookups included.
type accountsRendering struct {
	Signatures  []string `json:"signatures"`
	AccountKeys []struct {
		Pubkey string `json:"pubkey"`
	} `json:"accountKeys"`
}

// The first signature ("" when unreadable) and the keys, base58; an error is a transaction this release cannot read.
func renderedTransaction(transaction solanarpc.TransactionWithMeta) (string, []string, error) {
	if transaction.Transaction == nil || transaction.Transaction.GetRawJSON() == nil {
		return "", nil, errors.New("the node served no transaction rendered as json accounts")
	}
	raw := transaction.Transaction.GetRawJSON()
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
		parsed, err := solanago.PublicKeyFromBase58(key.Pubkey)
		if err != nil {
			return signature, nil, fmt.Errorf("account key %d %.44q: %w", index, key.Pubkey, err)
		}
		keys = append(keys, parsed.String())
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
	if errors.Is(err, solanaclient.ErrResponseTooLarge) {
		return nil, &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
			"read Solana slot %d: the answer is far larger than any block the cluster has produced, so the node or "+
				"a proxy in front of it is likely broken; point SOLANA_NODE_URL at another node, and report it if a "+
				"healthy node answers the same: %w", position, err)}
	}
	if err == nil {
		err = solanarpc.ErrNotConfirmed
	}
	fetchErr := fmt.Errorf("read Solana slot %d: %w", position, err)

	end := position + skipConfirmLookahead
	slots, listErr := s.rpc.GetBlocks(ctx, position, &end, s.commitment)
	if listErr != nil {
		return nil, errors.Join(fetchErr,
			fmt.Errorf("confirm whether Solana slot %d was skipped: %w", position, listErr))
	}
	next := uint64(0)
	for _, slot := range slots {
		if slot == position {
			// The node produced a block here and could not serve it.
			return nil, fetchErr
		}
		if slot > position && (next == 0 || slot < next) {
			next = slot
		}
	}
	if next == 0 {
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"Solana node listed no block in slots [%d,%d], so it cannot confirm slot %d is empty",
			position, end, position))
	}
	later, err := s.getBlock(ctx, next, solanarpc.TransactionDetailsNone)
	if err == nil && later == nil {
		err = solanarpc.ErrNotConfirmed
	}
	if err != nil {
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"read Solana slot %d to confirm slot %d is empty: %w", next, position, err))
	}
	// A missing parentSlot decodes as 0 and proves nothing.
	if later.ParentSlot >= position || later.ParentSlot == 0 {
		return nil, &scan.ReadFailure{Reason: NodeHistoryUnavailable, Err: errors.Join(fetchErr, fmt.Errorf(
			"Solana node lists slot %d as the next block after slot %d, but block %d names slot %d as its "+
				"parent: the node does not hold every block from slot %d on (it was pruned, or restarted from a "+
				"snapshot), so the scanner waits on slot %d; if this lasts, point SOLANA_NODE_URL at a node that "+
				"keeps them (docs/runbooks/lane-backlog-alerts.md, ScannerBehindHead)",
			next, position, next, later.ParentSlot, position, position))}
	}
	return nil, fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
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
	header scan.BlockHeader,
	index uint64,
	signature string,
	keys []string,
	meta *solanarpc.TransactionMeta,
) (Observation, error) {
	if meta == nil {
		return Observation{}, errors.New(
			"transaction has no metadata; its fee and balance changes are unknowable")
	}
	return Observation{
		// The first signature is the transaction's id on Solana.
		Signature:         signature,
		BlockHash:         header.Hash,
		Slot:              header.Position,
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
func tokenBalancesOf(balances []solanarpc.TokenBalance) []TokenBalance {
	if len(balances) == 0 {
		return nil
	}
	converted := make([]TokenBalance, 0, len(balances))
	for _, balance := range balances {
		entry := TokenBalance{
			AccountIndex: balance.AccountIndex,
			Mint:         balance.Mint.String(),
		}
		if balance.Owner != nil {
			owner := balance.Owner.String()
			entry.Owner = &owner
		}
		if balance.UiTokenAmount != nil {
			entry.RawAmount = balance.UiTokenAmount.Amount
			entry.Decimals = balance.UiTokenAmount.Decimals
		}
		converted = append(converted, entry)
	}
	return converted
}
