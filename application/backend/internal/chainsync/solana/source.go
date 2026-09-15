package solana

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/scan"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// ErrSlotSkipped reports that a slot permanently contains no block. It wraps
// scan.ErrNoBlockAtPosition, the only sentinel the shared scanner advances
// past; blockAt pays a second RPC to distinguish it from a transport failure.
var ErrSlotSkipped = fmt.Errorf(
	"%w: solana slot contains no block", scan.ErrNoBlockAtPosition)

// maxSupportedTransactionVersion admits versioned transactions up to v1
// (SIMD-0385, on devnet since September 2026). getBlock refuses the WHOLE
// block, not the transaction, when a caller declares a lower version than any
// transaction in it, so a lower declaration freezes the chain at the first
// such slot. The decoder reads balances and account keys, which every version
// carries the same way.
var maxSupportedTransactionVersion = solanarpc.MaxSupportedTransactionVersion1

// defaultHeadLookback bounds the search for the newest slot that contains a
// block, so a stalled cluster errors instead of an unbounded getBlocks range.
const defaultHeadLookback uint64 = 256

// RPC is the node-only subset the canonical Solana scanner uses; *rpc.Client
// from solana-go satisfies it, which is what the client wrapper's RPC() returns.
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

// RPCSource converts authoritative node blocks into the pure decoder's
// source-neutral observations. It never calls an explorer or indexer.
type RPCSource struct {
	rpc          RPC
	clock        func() time.Time
	commitment   solanarpc.CommitmentType
	headLookback uint64
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Commitment defaults to finalized; `processed` is not legal for getBlock.
	Commitment solanarpc.CommitmentType
	// HeadLookback defaults to defaultHeadLookback.
	HeadLookback uint64
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Solana RPC is required")
	}
	source := &RPCSource{
		rpc:          rpc,
		clock:        config.Clock,
		commitment:   config.Commitment,
		headLookback: config.HeadLookback,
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

// Heads reports the newest slot that actually contains a block: getSlot's
// current slot is frequently empty, and a head needs a hash. Finalized is
// reported only at the finalized commitment; Solana has no "safe" tag.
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

// Header returns a slot's identity without its transactions, and reports
// ErrSlotSkipped for a slot that has none.
func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsNone)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(position, block)
}

// Block returns a complete observation set or fails; a transaction without
// metadata has unknowable balance deltas and is refused.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
) (scan.BlockEnvelope[Observation], error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsFull)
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
	votes := 0
	for index, transaction := range block.Transactions {
		if index > math.MaxInt32 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d has an unreasonable transaction count", position)
		}
		vote, err := isSimpleVoteTransaction(transaction)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d transaction %d: %w", position, index, err)
		}
		if vote {
			votes++
			continue
		}
		observation, err := observationOf(header, uint64(index), transaction)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d transaction %d: %w", position, index, err)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	if votes > 0 {
		// Never silent: this filter drops roughly three quarters of mainnet.
		applog.L().Debug("dropped Solana consensus votes",
			"slot", position, "votes", votes, "kept", len(envelope.Observations))
	}
	return envelope, nil
}

// isSimpleVoteTransaction reports whether a transaction is a validator casting
// a consensus vote. Votes are three quarters of mainnet and each pays a fee,
// so they would become hundreds of millions of rows a day that nothing reads:
// a vote's fee payer can never be a deposit wallet or the treasury. The test
// is narrow (ONE instruction, and it is the vote program), matching Solana's
// own is_simple_vote_transaction; anything alongside could hide a transfer.
func isSimpleVoteTransaction(transaction solanarpc.TransactionWithMeta) (bool, error) {
	decoded, err := transaction.GetTransaction()
	if err != nil {
		return false, fmt.Errorf("decode transaction: %w", err)
	}
	if decoded == nil || len(decoded.Message.Instructions) != 1 {
		return false, nil
	}
	program, err := decoded.Message.Program(decoded.Message.Instructions[0].ProgramIDIndex)
	if err != nil {
		// An unresolvable program is not evidence of a vote.
		return false, nil
	}
	return program.Equals(solanago.VoteProgramID), nil
}

// newestSlotWithBlock walks back from a possibly-empty tip to the newest slot
// that has contents.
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

// skipConfirmLookahead is how far past a slot blockAt looks for a LATER block,
// the proof that the node reached the slot; it must exceed the longest run of
// consecutive skips (64 at finalized commitment is a cluster-wide halt).
const skipConfirmLookahead uint64 = 64

// blockAt fetches one slot and distinguishes "this slot is empty" from "the
// node could not answer". getBlock's error codes are rewritten by providers,
// so getBlocks decides. An empty list is never enough: an endpoint is a pool
// of backends at different heights, and one behind the tip answers exactly
// like a genuinely empty slot. A skip requires the node to name a block it
// produced LATER.
func (s *RPCSource) blockAt(
	ctx context.Context,
	position uint64,
	details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	block, err := s.rpc.GetBlockWithOpts(ctx, position, &solanarpc.GetBlockOpts{
		Encoding:                       solanago.EncodingBase64,
		Commitment:                     s.commitment,
		TransactionDetails:             details,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
	if err == nil && block != nil {
		return block, nil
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
	for _, slot := range slots {
		if slot == position {
			// The node produced a block here and could not serve it.
			return nil, fetchErr
		}
	}
	if len(slots) == 0 {
		// This node never demonstrated that it reached the slot.
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"Solana node listed no block in slots [%d,%d], so it cannot confirm slot %d is empty",
			position, end, position))
	}
	return nil, fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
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
		// A height, not a slot: slots skip and heights do not, and a
		// transaction's blockhash horizon (lastValidBlockHeight) is a height.
		// The sweep exit's no-send proof reads it from the block row.
		header.Metadata = map[string]any{"block_height": *block.BlockHeight}
	}
	return header, nil
}

// observationOf assembles one transaction's source-neutral observation.
func observationOf(
	header scan.BlockHeader,
	index uint64,
	transaction solanarpc.TransactionWithMeta,
) (Observation, error) {
	if transaction.Meta == nil {
		return Observation{}, errors.New(
			"transaction has no metadata; its fee and balance changes are unknowable")
	}
	decoded, err := transaction.GetTransaction()
	if err != nil {
		return Observation{}, fmt.Errorf("decode transaction: %w", err)
	}
	if len(decoded.Signatures) == 0 {
		return Observation{}, errors.New("transaction carries no signature")
	}

	return Observation{
		// The first signature is the transaction's id on Solana.
		Signature:         decoded.Signatures[0].String(),
		BlockHash:         header.Hash,
		Slot:              header.Position,
		TransactionIndex:  index,
		AccountKeys:       accountKeySpace(decoded, transaction.Meta),
		PreBalances:       transaction.Meta.PreBalances,
		PostBalances:      transaction.Meta.PostBalances,
		FeeLamports:       transaction.Meta.Fee,
		Succeeded:         transaction.Meta.Err == nil,
		PreTokenBalances:  tokenBalancesOf(transaction.Meta.PreTokenBalances),
		PostTokenBalances: tokenBalancesOf(transaction.Meta.PostTokenBalances),
	}, nil
}

// accountKeySpace rebuilds the index space the balance arrays are addressed
// by: static message keys, then the loaded lookup-table addresses, writable
// first, then readonly. The loaded addresses are already in the getBlock
// response.
func accountKeySpace(
	transaction *solanago.Transaction,
	meta *solanarpc.TransactionMeta,
) []string {
	keys := make([]string, 0,
		len(transaction.Message.AccountKeys)+
			len(meta.LoadedAddresses.Writable)+len(meta.LoadedAddresses.ReadOnly))
	for _, key := range transaction.Message.AccountKeys {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.Writable {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.ReadOnly {
		keys = append(keys, key.String())
	}
	return keys
}

// tokenBalancesOf copies the node's token balances verbatim. A missing
// uiTokenAmount becomes an empty raw amount, not a zero: the decoder refuses
// it for an allowlisted mint and ignores it for every other.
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
